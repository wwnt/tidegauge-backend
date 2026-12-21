package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"

	"github.com/google/uuid"
)

// ingestAdvisoryLockKey serializes sequence-generating writes to item_data and status_events
// so identity seq assignment matches commit order and concurrent relay cursor readers never skip committed rows.
const ingestAdvisoryLockKey int64 = 0x746964655f696e67

// IngestPoint represents one sensor or GPIO value sample to persist idempotently.
type IngestPoint struct {
	StationID  uuid.UUID
	ItemName   string
	RecordedAt time.Time
	Value      float64
	IsGPIO     bool
}

// IngestStatusEvent represents one station or item status transition to persist idempotently.
// ItemName == "" represents a station-level event.
type IngestStatusEvent struct {
	StationID uuid.UUID
	ItemName  string
	ChangedAt time.Time
	Status    common.Status
	Detail    string
}

// StationCursorUpdate records the station client's latest acknowledged SQLite cursors.
type StationCursorUpdate struct {
	StationID      uuid.UUID
	ClientLogID    uuid.UUID
	AckedDataSeq   int64
	AckedStatusSeq int64
}

// UpstreamCursorUpdate records the downstream's latest consumed feed cursors for an upstream.
type UpstreamCursorUpdate struct {
	UpstreamID   int
	LogID        uuid.UUID
	DataCursor   int64
	StatusCursor int64
}

// UpstreamScopeUpdate marks completed scoped backfill targets in upstream_sync_scopes
// atomically inside the same Ingest transaction as the backfilled rows.
type UpstreamScopeUpdate struct {
	UpstreamID   int
	Targets      []UpstreamScopeTarget
	StatusSynced bool
	DataSynced   bool
}

// InsertedPoint describes a point newly inserted into item_data (not a duplicate).
type InsertedPoint struct {
	StationID  uuid.UUID
	ItemName   string
	RecordedAt time.Time
	Value      float64
	IsGPIO     bool
}

// InsertedStatusEvent describes a status transition newly inserted into status_events.
type InsertedStatusEvent struct {
	Seq       int64
	StationID uuid.UUID
	ItemName  string
	ChangedAt time.Time
	Status    common.Status
	Detail    string
}

// IngestResult returns rows newly committed in the Ingest transaction.
//
// StatusEvents contains every newly inserted historical row in status_events (for audit and
// downstream relay feed propagation). AppliedStatuses contains at most one event per
// (station_id, item_name) whose monotonic UPDATE actually advanced stations.status or
// items.status in this transaction — callers pushing live status updates to browsers must use
// AppliedStatuses so historical backfills never clobber newer live state.
type IngestResult struct {
	DataPoints      []InsertedPoint
	StatusEvents    []InsertedStatusEvent
	AppliedStatuses []InsertedStatusEvent
}

type stationItemKey struct {
	stationID uuid.UUID
	itemName  string
}

type pointDedupKey struct {
	itemID        int
	recordedMicro int64
}

type statusDedupKey struct {
	stationID    uuid.UUID
	itemName     string
	changedMicro int64
	status       common.Status
}

// Ingest atomically persists data points, status events, monotonic station/item current status
// updates, and optional station or upstream cursor progress under a transaction-scoped advisory lock.
func Ingest(
	points []IngestPoint,
	statuses []IngestStatusEvent,
	stationCursor *StationCursorUpdate,
	upstreamCursor *UpstreamCursorUpdate,
) (IngestResult, error) {
	return ingest(points, statuses, stationCursor, upstreamCursor, nil)
}

// IngestBackfill atomically persists scoped backfill points or status events together with
// upstream_sync_scopes completion markers under the same transaction-scoped advisory lock.
func IngestBackfill(
	points []IngestPoint,
	statuses []IngestStatusEvent,
	scopeUpdate *UpstreamScopeUpdate,
) (IngestResult, error) {
	return ingest(points, statuses, nil, nil, scopeUpdate)
}

func ingest(
	points []IngestPoint,
	statuses []IngestStatusEvent,
	stationCursor *StationCursorUpdate,
	upstreamCursor *UpstreamCursorUpdate,
	scopeUpdate *UpstreamScopeUpdate,
) (IngestResult, error) {
	hasScopeUpdate := scopeUpdate != nil && len(scopeUpdate.Targets) > 0 && (scopeUpdate.StatusSynced || scopeUpdate.DataSynced)
	if len(points) == 0 && len(statuses) == 0 && stationCursor == nil && upstreamCursor == nil && !hasScopeUpdate {
		return IngestResult{}, nil
	}

	tx, err := TideDB.Begin()
	if err != nil {
		return IngestResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.Exec(`select pg_advisory_xact_lock($1)`, ingestAdvisoryLockKey); err != nil {
		return IngestResult{}, err
	}

	var result IngestResult
	if len(points) > 0 {
		result.DataPoints, err = ingestPointsTx(tx, points)
		if err != nil {
			return IngestResult{}, err
		}
	}

	if len(statuses) > 0 {
		result.StatusEvents, result.AppliedStatuses, err = ingestStatusesTx(tx, statuses)
		if err != nil {
			return IngestResult{}, err
		}
	}

	if stationCursor != nil {
		if _, err = tx.Exec(
			`update stations
			    set client_log_id = $2,
			        acked_data_seq = greatest(acked_data_seq, $3),
			        acked_status_seq = greatest(acked_status_seq, $4)
			  where id = $1`,
			stationCursor.StationID, stationCursor.ClientLogID,
			stationCursor.AckedDataSeq, stationCursor.AckedStatusSeq,
		); err != nil {
			return IngestResult{}, err
		}
	}

	if upstreamCursor != nil {
		if _, err = tx.Exec(
			`update upstreams set log_id = $2, data_cursor = $3, status_cursor = $4 where id = $1`,
			upstreamCursor.UpstreamID, upstreamCursor.LogID,
			upstreamCursor.DataCursor, upstreamCursor.StatusCursor,
		); err != nil {
			return IngestResult{}, err
		}
	}

	if hasScopeUpdate {
		if err = markUpstreamScopesTx(tx, scopeUpdate); err != nil {
			return IngestResult{}, err
		}
	}

	if err = tx.Commit(); err != nil {
		return IngestResult{}, err
	}
	return result, nil
}

func markUpstreamScopesTx(tx *sql.Tx, update *UpstreamScopeUpdate) error {
	stationIDs := make([]string, len(update.Targets))
	itemNames := make([]string, len(update.Targets))
	for i, t := range update.Targets {
		stationIDs[i] = t.StationID.String()
		itemNames[i] = t.ItemName
	}

	var query string
	switch {
	case update.StatusSynced && update.DataSynced:
		query = `
			insert into upstream_sync_scopes (upstream_id, station_id, item_name, status_synced, data_synced)
			select $1, u.station_id, u.item_name, true, true
			  from unnest($2::uuid[], $3::varchar[]) as u(station_id, item_name)
			on conflict (upstream_id, station_id, item_name) do update
			   set status_synced = true, data_synced = true`
	case update.StatusSynced:
		query = `
			insert into upstream_sync_scopes (upstream_id, station_id, item_name, status_synced, data_synced)
			select $1, u.station_id, u.item_name, true, (u.item_name = '')
			  from unnest($2::uuid[], $3::varchar[]) as u(station_id, item_name)
			on conflict (upstream_id, station_id, item_name) do update
			   set status_synced = true`
	case update.DataSynced:
		query = `
			insert into upstream_sync_scopes (upstream_id, station_id, item_name, status_synced, data_synced)
			select $1, u.station_id, u.item_name, false, true
			  from unnest($2::uuid[], $3::varchar[]) as u(station_id, item_name)
			on conflict (upstream_id, station_id, item_name) do update
			   set data_synced = true`
	default:
		return nil
	}

	_, err := tx.Exec(query, update.UpstreamID, stationIDs, itemNames)
	return err
}

func resolveItemIDsTx(tx *sql.Tx, points []IngestPoint) (map[stationItemKey]int, error) {
	stationSet := make(map[uuid.UUID]struct{})
	needed := make(map[stationItemKey]struct{})
	for _, pt := range points {
		stationSet[pt.StationID] = struct{}{}
		needed[stationItemKey{stationID: pt.StationID, itemName: pt.ItemName}] = struct{}{}
	}

	stationIDs := make([]string, 0, len(stationSet))
	for id := range stationSet {
		stationIDs = append(stationIDs, id.String())
	}

	resolved := make(map[stationItemKey]int, len(needed))
	rows, err := tx.Query(`select id, station_id, name from items where station_id = any($1::uuid[])`, stationIDs)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var (
			id        int
			stationID uuid.UUID
			name      string
		)
		if err = rows.Scan(&id, &stationID, &name); err != nil {
			_ = rows.Close()
			return nil, err
		}
		resolved[stationItemKey{stationID: stationID, itemName: name}] = id
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var missing []stationItemKey
	for k := range needed {
		if _, ok := resolved[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return resolved, nil
	}

	sort.Slice(missing, func(i, j int) bool {
		if a, b := missing[i].stationID.String(), missing[j].stationID.String(); a != b {
			return a < b
		}
		return missing[i].itemName < missing[j].itemName
	})

	for _, k := range missing {
		if _, err = tx.Exec(
			`insert into items(station_id, name, deleted_at) values ($1, $2, now()) on conflict (station_id, name) do nothing`,
			k.stationID, k.itemName,
		); err != nil {
			return nil, err
		}
		var id int
		if err = tx.QueryRow(`select id from items where station_id = $1 and name = $2`, k.stationID, k.itemName).Scan(&id); err != nil {
			return nil, err
		}
		resolved[k] = id
	}
	return resolved, nil
}

func ingestPointsTx(tx *sql.Tx, points []IngestPoint) ([]InsertedPoint, error) {
	itemIDs, err := resolveItemIDsTx(tx, points)
	if err != nil {
		return nil, err
	}

	seen := make(map[pointDedupKey]IngestPoint, len(points))
	itemIDArgs := make([]int, 0, len(points))
	tsArgs := make([]time.Time, 0, len(points))
	valArgs := make([]float64, 0, len(points))
	gpioLatest := make(map[int]time.Time)

	for _, pt := range points {
		itemID := itemIDs[stationItemKey{stationID: pt.StationID, itemName: pt.ItemName}]
		recordedAt := pt.RecordedAt.UTC().Truncate(time.Microsecond)
		key := pointDedupKey{itemID: itemID, recordedMicro: recordedAt.UnixMicro()}
		if _, dup := seen[key]; dup {
			continue
		}
		pt.RecordedAt = recordedAt
		seen[key] = pt
		itemIDArgs = append(itemIDArgs, itemID)
		tsArgs = append(tsArgs, recordedAt)
		valArgs = append(valArgs, pt.Value)
		if pt.IsGPIO {
			if prev, ok := gpioLatest[itemID]; !ok || recordedAt.After(prev) {
				gpioLatest[itemID] = recordedAt
			}
		}
	}

	rows, err := tx.Query(
		`insert into item_data(item_id, recorded_at, value)
		 select u.item_id, u.recorded_at, u.value
		   from unnest($1::int[], $2::timestamptz[], $3::double precision[]) as u(item_id, recorded_at, value)
		 on conflict (item_id, recorded_at) do nothing
		 returning item_id, recorded_at, value`,
		itemIDArgs, tsArgs, valArgs,
	)
	if err != nil {
		return nil, err
	}

	var inserted []InsertedPoint
	for rows.Next() {
		var (
			itemID     int
			recordedAt time.Time
			val        float64
		)
		if err = rows.Scan(&itemID, &recordedAt, &val); err != nil {
			_ = rows.Close()
			return nil, err
		}
		recordedAt = recordedAt.UTC().Truncate(time.Microsecond)
		orig := seen[pointDedupKey{itemID: itemID, recordedMicro: recordedAt.UnixMicro()}]
		inserted = append(inserted, InsertedPoint{
			StationID:  orig.StationID,
			ItemName:   orig.ItemName,
			RecordedAt: recordedAt,
			Value:      val,
			IsGPIO:     orig.IsGPIO,
		})
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for itemID, ts := range gpioLatest {
		if _, err = tx.Exec(
			`update items set status = $2, status_changed_at = $3
			  where id = $1
			    and (status_changed_at < $3 or (status_changed_at = $3 and status != $2))`,
			itemID, common.NoStatus, ts,
		); err != nil {
			return nil, err
		}
	}
	return inserted, nil
}

func ingestStatusesTx(tx *sql.Tx, statuses []IngestStatusEvent) ([]InsertedStatusEvent, []InsertedStatusEvent, error) {
	seen := make(map[statusDedupKey]struct{}, len(statuses))
	latestTarget := make(map[stationItemKey]IngestStatusEvent)

	stationIDArgs := make([]string, 0, len(statuses))
	itemNameArgs := make([]string, 0, len(statuses))
	tsArgs := make([]time.Time, 0, len(statuses))
	statusArgs := make([]string, 0, len(statuses))
	detailArgs := make([]string, 0, len(statuses))

	for _, ev := range statuses {
		changedAt := ev.ChangedAt.UTC().Truncate(time.Microsecond)
		ev.ChangedAt = changedAt

		targetKey := stationItemKey{stationID: ev.StationID, itemName: ev.ItemName}
		if prev, ok := latestTarget[targetKey]; !ok || !changedAt.Before(prev.ChangedAt) {
			latestTarget[targetKey] = ev
		}

		dedupKey := statusDedupKey{
			stationID:    ev.StationID,
			itemName:     ev.ItemName,
			changedMicro: changedAt.UnixMicro(),
			status:       ev.Status,
		}
		if _, dup := seen[dedupKey]; dup {
			continue
		}
		seen[dedupKey] = struct{}{}

		stationIDArgs = append(stationIDArgs, ev.StationID.String())
		itemNameArgs = append(itemNameArgs, ev.ItemName)
		tsArgs = append(tsArgs, changedAt)
		statusArgs = append(statusArgs, ev.Status)
		detailArgs = append(detailArgs, ev.Detail)
	}

	rows, err := tx.Query(
		`insert into status_events(station_id, item_name, changed_at, status, detail)
		 select u.station_id, u.item_name, u.changed_at, u.status, u.detail
		   from unnest($1::uuid[], $2::varchar[], $3::timestamptz[], $4::varchar[], $5::text[])
		        as u(station_id, item_name, changed_at, status, detail)
		 on conflict (station_id, item_name, changed_at, status) do nothing
		 returning seq, station_id, item_name, changed_at, status, detail`,
		stationIDArgs, itemNameArgs, tsArgs, statusArgs, detailArgs,
	)
	if err != nil {
		return nil, nil, err
	}

	var inserted []InsertedStatusEvent
	insertedByKey := make(map[statusDedupKey]InsertedStatusEvent, len(statuses))
	for rows.Next() {
		var ev InsertedStatusEvent
		if err = rows.Scan(&ev.Seq, &ev.StationID, &ev.ItemName, &ev.ChangedAt, &ev.Status, &ev.Detail); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		ev.ChangedAt = ev.ChangedAt.UTC().Truncate(time.Microsecond)
		inserted = append(inserted, ev)
		insertedByKey[statusDedupKey{
			stationID:    ev.StationID,
			itemName:     ev.ItemName,
			changedMicro: ev.ChangedAt.UnixMicro(),
			status:       ev.Status,
		}] = ev
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()

	applied, err := applyLatestStatusesTx(tx, latestTarget, insertedByKey)
	if err != nil {
		return nil, nil, err
	}
	return inserted, applied, nil
}

func applyLatestStatusesTx(
	tx *sql.Tx,
	latestTarget map[stationItemKey]IngestStatusEvent,
	insertedByKey map[statusDedupKey]InsertedStatusEvent,
) ([]InsertedStatusEvent, error) {
	if len(latestTarget) == 0 {
		return nil, nil
	}

	targets := make([]stationItemKey, 0, len(latestTarget))
	for k := range latestTarget {
		targets = append(targets, k)
	}
	sort.Slice(targets, func(i, j int) bool {
		if a, b := targets[i].stationID.String(), targets[j].stationID.String(); a != b {
			return a < b
		}
		return targets[i].itemName < targets[j].itemName
	})

	var applied []InsertedStatusEvent
	for _, target := range targets {
		latest := latestTarget[target]
		var (
			res sql.Result
			err error
		)
		if target.itemName == "" {
			res, err = tx.Exec(
				`update stations set status = $2, status_changed_at = $3
				  where id = $1
				    and (status_changed_at < $3 or (status_changed_at = $3 and status != $2))`,
				target.stationID, latest.Status, latest.ChangedAt,
			)
		} else {
			res, err = tx.Exec(
				`update items set status = $3, status_changed_at = $4
				  where station_id = $1 and name = $2
				    and (status_changed_at < $4 or (status_changed_at = $4 and status != $3))`,
				target.stationID, target.itemName, latest.Status, latest.ChangedAt,
			)
		}
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}

		ev := InsertedStatusEvent{
			StationID: latest.StationID,
			ItemName:  latest.ItemName,
			ChangedAt: latest.ChangedAt,
			Status:    latest.Status,
			Detail:    latest.Detail,
		}
		key := statusDedupKey{
			stationID:    latest.StationID,
			itemName:     latest.ItemName,
			changedMicro: latest.ChangedAt.UnixMicro(),
			status:       latest.Status,
		}
		if ins, ok := insertedByKey[key]; ok {
			ev.Seq = ins.Seq
			ev.Detail = ins.Detail
		} else {
			var seq int64
			var detail string
			qErr := tx.QueryRow(
				`select seq, detail from status_events
				  where station_id = $1 and item_name = $2 and changed_at = $3 and status = $4`,
				latest.StationID, latest.ItemName, latest.ChangedAt, latest.Status,
			).Scan(&seq, &detail)
			if qErr == nil {
				ev.Seq = seq
				ev.Detail = detail
			} else if qErr != sql.ErrNoRows {
				return nil, qErr
			}
		}
		applied = append(applied, ev)
	}
	return applied, nil
}

// GetStationCursor reads a station's stored client_log_id and sequence watermarks.
func GetStationCursor(stationID uuid.UUID) (clientLogID uuid.UUID, ackedDataSeq, ackedStatusSeq int64, err error) {
	var rawClientLogID uuid.NullUUID
	err = TideDB.QueryRow(
		`select client_log_id, acked_data_seq, acked_status_seq from stations where id = $1`,
		stationID,
	).Scan(&rawClientLogID, &ackedDataSeq, &ackedStatusSeq)
	if err != nil {
		return uuid.Nil, 0, 0, err
	}
	if rawClientLogID.Valid {
		clientLogID = rawClientLogID.UUID
	}
	return clientLogID, ackedDataSeq, ackedStatusSeq, nil
}

// ResetStationCursor resets a station's stored cursor when its local SQLite log_id changes.
func ResetStationCursor(stationID, clientLogID uuid.UUID) error {
	_, err := TideDB.Exec(
		`update stations set client_log_id = $2, acked_data_seq = 0, acked_status_seq = 0 where id = $1`,
		stationID, clientLogID,
	)
	return err
}

// RelayFeedPage holds a snapshot-consistent incremental page returned by QueryRelayFeed.
type RelayFeedPage struct {
	SyncState     SyncState
	Columns       []syncwire.DataColumn
	NextDataSeq   int64
	DataHasMore   bool
	StatusEvents  []syncwire.StatusEvent
	NextStatusSeq int64
	StatusHasMore bool
}

// QueryRelayFeed reads sync_state plus ordered incremental item_data and status_events rows
// after the given sequence cursors inside a single REPEATABLE READ read-only snapshot,
// enforcing data_delay_sec barrier semantics and per-user permission filtering.
func QueryRelayFeed(
	username string,
	isAdmin bool,
	dataAfter int64,
	statusAfter int64,
	limit int,
	dataDelay time.Duration,
) (RelayFeedPage, error) {
	if limit <= 0 {
		limit = 1000
	}

	tx, err := TideDB.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return RelayFeedPage{}, err
	}
	defer func() { _ = tx.Rollback() }()

	syncState, err := getSyncStateQuery(tx)
	if err != nil {
		return RelayFeedPage{}, err
	}

	var dataUpperSeq *int64
	if dataDelay > 0 {
		cutoff := time.Now().UTC().Add(-dataDelay)
		// Do not advance nextDataSeq past the earliest row still inside the delay window,
		// otherwise rows at higher seqs would pull the cursor over it permanently.
		var barrier sql.NullInt64
		if err = tx.QueryRow(
			`select min(seq) from item_data where seq > $1 and recorded_at > $2`,
			dataAfter, cutoff,
		).Scan(&barrier); err != nil {
			return RelayFeedPage{}, err
		}
		if barrier.Valid {
			v := barrier.Int64 - 1
			dataUpperSeq = &v
		}
	}

	columns, nextDataSeq, dataHasMore, err := queryRelayDataColumnsTx(tx, username, isAdmin, dataAfter, dataUpperSeq, limit)
	if err != nil {
		return RelayFeedPage{}, err
	}

	events, nextStatusSeq, statusHasMore, err := queryRelayStatusEventsTx(tx, username, isAdmin, statusAfter, limit)
	if err != nil {
		return RelayFeedPage{}, err
	}

	return RelayFeedPage{
		SyncState:     syncState,
		Columns:       columns,
		NextDataSeq:   nextDataSeq,
		DataHasMore:   dataHasMore,
		StatusEvents:  events,
		NextStatusSeq: nextStatusSeq,
		StatusHasMore: statusHasMore,
	}, nil
}

func queryRelayDataColumnsTx(
	tx *sql.Tx,
	username string,
	isAdmin bool,
	dataAfter int64,
	upperSeq *int64,
	limit int,
) (columns []syncwire.DataColumn, nextSeq int64, hasMore bool, err error) {
	nextSeq = dataAfter
	if upperSeq != nil && *upperSeq <= dataAfter {
		return nil, dataAfter, false, nil
	}

	query := `
		select d.seq, i.station_id, i.name, d.recorded_at, d.value,
		       case when $3 then true
		            else exists (
		                select 1 from permissions_item_data p
		                 where p.username = $4 and p.station_id = i.station_id and p.item_name = i.name
		            )
		       end as allowed
		  from item_data d
		  join items i on i.id = d.item_id
		 where d.seq > $1`
	args := []any{dataAfter, limit + 1, isAdmin, username}
	if upperSeq != nil {
		query += ` and d.seq <= $5`
		args = append(args, *upperSeq)
	}
	query += ` order by d.seq asc limit $2`

	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, dataAfter, false, err
	}
	defer func() { _ = rows.Close() }()

	colIndex := make(map[stationItemKey]int)
	scanned := 0
	for rows.Next() {
		var (
			seq        int64
			stationID  uuid.UUID
			itemName   string
			recordedAt time.Time
			value      float64
			allowed    bool
		)
		if err = rows.Scan(&seq, &stationID, &itemName, &recordedAt, &value, &allowed); err != nil {
			return nil, dataAfter, false, err
		}
		if scanned == limit {
			hasMore = true
			break
		}
		scanned++
		nextSeq = seq
		if !allowed {
			continue
		}
		key := stationItemKey{stationID: stationID, itemName: itemName}
		idx, ok := colIndex[key]
		if !ok {
			idx = len(columns)
			colIndex[key] = idx
			columns = append(columns, syncwire.DataColumn{
				StationID: stationID,
				ItemName:  itemName,
			})
		}
		columns[idx].Timestamps = append(columns[idx].Timestamps, recordedAt.UnixMilli())
		columns[idx].Values = append(columns[idx].Values, value)
	}
	if err = rows.Err(); err != nil {
		return nil, dataAfter, false, err
	}
	return columns, nextSeq, hasMore, nil
}

func queryRelayStatusEventsTx(
	tx *sql.Tx,
	username string,
	isAdmin bool,
	statusAfter int64,
	limit int,
) (events []syncwire.StatusEvent, nextSeq int64, hasMore bool, err error) {
	nextSeq = statusAfter
	rows, err := tx.Query(`
		select e.seq, e.station_id, e.item_name, e.changed_at, e.status, e.detail,
		       case when $3 then true
		            when e.item_name = '' then exists (
		                select 1 from permissions_item_data p
		                 where p.username = $4 and p.station_id = e.station_id
		            )
		            else exists (
		                select 1 from permissions_item_data p
		                 where p.username = $4 and p.station_id = e.station_id and p.item_name = e.item_name
		            )
		       end as allowed
		  from status_events e
		 where e.seq > $1
		 order by e.seq asc
		 limit $2`,
		statusAfter, limit+1, isAdmin, username,
	)
	if err != nil {
		return nil, statusAfter, false, err
	}
	defer func() { _ = rows.Close() }()

	scanned := 0
	for rows.Next() {
		var (
			seq       int64
			stationID uuid.UUID
			itemName  string
			changedAt time.Time
			status    string
			detail    string
			allowed   bool
		)
		if err = rows.Scan(&seq, &stationID, &itemName, &changedAt, &status, &detail, &allowed); err != nil {
			return nil, statusAfter, false, err
		}
		if scanned == limit {
			hasMore = true
			break
		}
		scanned++
		nextSeq = seq
		if !allowed {
			continue
		}
		events = append(events, syncwire.StatusEvent{
			StationID: stationID,
			ItemName:  itemName,
			ChangedAt: changedAt.UnixMilli(),
			Status:    status,
			Detail:    detail,
		})
	}
	if err = rows.Err(); err != nil {
		return nil, statusAfter, false, err
	}
	return events, nextSeq, hasMore, nil
}

var (
	// ErrBackfillForbidden indicates at least one requested backfill target is not permitted for the caller.
	ErrBackfillForbidden = errors.New("backfill target forbidden")
	// ErrInvalidBackfillKind indicates an unsupported backfill kind in RelayBackfillRequest.
	ErrInvalidBackfillKind = errors.New("invalid backfill kind")
)

func loadPermittedTargetsTx(tx *sql.Tx, username string) (map[uuid.UUID]map[string]struct{}, error) {
	rows, err := tx.Query(`select station_id, item_name from permissions_item_data where username = $1`, username)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	permitted := make(map[uuid.UUID]map[string]struct{})
	for rows.Next() {
		var (
			stationID uuid.UUID
			itemName  string
		)
		if err = rows.Scan(&stationID, &itemName); err != nil {
			return nil, err
		}
		items := permitted[stationID]
		if items == nil {
			items = make(map[string]struct{})
			permitted[stationID] = items
		}
		items[itemName] = struct{}{}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return permitted, nil
}

func isBackfillTargetPermitted(permitted map[uuid.UUID]map[string]struct{}, isAdmin bool, t syncwire.BackfillTarget) bool {
	if isAdmin {
		return true
	}
	items := permitted[t.StationID]
	if t.ItemName == "" {
		return len(items) > 0
	}
	_, ok := items[t.ItemName]
	return ok
}

// QueryRelayBackfill paginates historical status_events or item_data for an explicit list of
// relay targets inside a single REPEATABLE READ snapshot.
//
// Each target uses its dedicated B-tree index (status_events_lookup_idx for status,
// item_data primary key for data) with microsecond keyset pagination, packing multiple small
// targets into a single response up to limit rows.
func QueryRelayBackfill(
	username string,
	isAdmin bool,
	req syncwire.RelayBackfillRequest,
	limit int,
	dataDelay time.Duration,
) (syncwire.RelayBackfill, error) {
	if req.Kind != syncwire.BackfillKindStatus && req.Kind != syncwire.BackfillKindData {
		return syncwire.RelayBackfill{}, ErrInvalidBackfillKind
	}
	if limit <= 0 {
		limit = 1000
	}

	tx, err := TideDB.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return syncwire.RelayBackfill{}, err
	}
	defer func() { _ = tx.Rollback() }()

	syncState, err := getSyncStateQuery(tx)
	if err != nil {
		return syncwire.RelayBackfill{}, err
	}

	var permitted map[uuid.UUID]map[string]struct{}
	if !isAdmin {
		permitted, err = loadPermittedTargetsTx(tx, username)
		if err != nil {
			return syncwire.RelayBackfill{}, err
		}
		for _, target := range req.Targets {
			if !isBackfillTargetPermitted(permitted, false, target) {
				return syncwire.RelayBackfill{}, ErrBackfillForbidden
			}
		}
	}

	resp := syncwire.RelayBackfill{LogID: syncState.LogID}
	if len(req.Targets) == 0 {
		return resp, nil
	}

	switch req.Kind {
	case syncwire.BackfillKindStatus:
		if err = queryRelayBackfillStatusTx(tx, req, limit, &resp); err != nil {
			return syncwire.RelayBackfill{}, err
		}
	case syncwire.BackfillKindData:
		if err = queryRelayBackfillDataTx(tx, req, limit, dataDelay, &resp); err != nil {
			return syncwire.RelayBackfill{}, err
		}
	}
	return resp, nil
}

func queryRelayBackfillStatusTx(tx *sql.Tx, req syncwire.RelayBackfillRequest, limit int, resp *syncwire.RelayBackfill) error {
	totalRows := 0
	for i, target := range req.Targets {
		remaining := limit - totalRows
		if remaining <= 0 {
			resp.CompletedCount = i
			resp.HasMore = true
			resp.HasNextCursor = false
			return nil
		}

		var (
			rows *sql.Rows
			err  error
		)
		if i == 0 && req.HasAfter {
			rows, err = tx.Query(`
				select seq, changed_at, status, detail
				  from status_events
				 where station_id = $1 and item_name = $2
				   and (changed_at, seq) > ($3, $4)
				 order by changed_at asc, seq asc
				 limit $5`,
				target.StationID, target.ItemName,
				time.UnixMicro(req.AfterMicro).UTC(), req.AfterSeq,
				remaining+1,
			)
		} else {
			rows, err = tx.Query(`
				select seq, changed_at, status, detail
				  from status_events
				 where station_id = $1 and item_name = $2
				 order by changed_at asc, seq asc
				 limit $3`,
				target.StationID, target.ItemName, remaining+1,
			)
		}
		if err != nil {
			return err
		}

		var (
			count         int
			lastMicro     int64
			lastSeq       int64
			targetHasMore bool
		)
		for rows.Next() {
			var (
				seq       int64
				changedAt time.Time
				status    string
				detail    string
			)
			if err = rows.Scan(&seq, &changedAt, &status, &detail); err != nil {
				_ = rows.Close()
				return err
			}
			if count == remaining {
				targetHasMore = true
				break
			}
			count++
			totalRows++
			changedUTC := changedAt.UTC()
			lastMicro = changedUTC.UnixMicro()
			lastSeq = seq
			resp.StatusEvents = append(resp.StatusEvents, syncwire.StatusEvent{
				StationID: target.StationID,
				ItemName:  target.ItemName,
				ChangedAt: changedUTC.UnixMilli(),
				Status:    status,
				Detail:    detail,
			})
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if targetHasMore {
			resp.CompletedCount = i
			resp.HasMore = true
			resp.HasNextCursor = true
			resp.NextAfterMicro = lastMicro
			resp.NextAfterSeq = lastSeq
			return nil
		}
		resp.CompletedCount = i + 1
	}
	return nil
}

func queryRelayBackfillDataTx(tx *sql.Tx, req syncwire.RelayBackfillRequest, limit int, dataDelay time.Duration, resp *syncwire.RelayBackfill) error {
	var cutoff *time.Time
	if dataDelay > 0 {
		c := time.Now().UTC().Add(-dataDelay)
		cutoff = &c
	}

	totalRows := 0
	for i, target := range req.Targets {
		if target.ItemName == "" {
			resp.CompletedCount = i + 1
			continue
		}
		remaining := limit - totalRows
		if remaining <= 0 {
			resp.CompletedCount = i
			resp.HasMore = true
			resp.HasNextCursor = false
			return nil
		}

		var itemID int
		err := tx.QueryRow(
			`select id from items where station_id = $1 and name = $2`,
			target.StationID, target.ItemName,
		).Scan(&itemID)
		if errors.Is(err, sql.ErrNoRows) {
			resp.CompletedCount = i + 1
			continue
		}
		if err != nil {
			return err
		}

		query := `select recorded_at, value from item_data where item_id = $1`
		args := []any{itemID}
		if i == 0 && req.HasAfter {
			args = append(args, time.UnixMicro(req.AfterMicro).UTC())
			query += fmt.Sprintf(` and recorded_at > $%d`, len(args))
		}
		if cutoff != nil {
			args = append(args, *cutoff)
			query += fmt.Sprintf(` and recorded_at <= $%d`, len(args))
		}
		args = append(args, remaining+1)
		query += fmt.Sprintf(` order by recorded_at asc limit $%d`, len(args))

		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}

		var (
			timestamps    []int64
			values        []float64
			count         int
			lastMicro     int64
			targetHasMore bool
		)
		for rows.Next() {
			var (
				recordedAt time.Time
				value      float64
			)
			if err = rows.Scan(&recordedAt, &value); err != nil {
				_ = rows.Close()
				return err
			}
			if count == remaining {
				targetHasMore = true
				break
			}
			count++
			totalRows++
			recUTC := recordedAt.UTC()
			lastMicro = recUTC.UnixMicro()
			timestamps = append(timestamps, recUTC.UnixMilli())
			values = append(values, value)
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if len(timestamps) > 0 {
			resp.Columns = append(resp.Columns, syncwire.DataColumn{
				StationID:  target.StationID,
				ItemName:   target.ItemName,
				Timestamps: timestamps,
				Values:     values,
			})
		}

		if targetHasMore {
			resp.CompletedCount = i
			resp.HasMore = true
			resp.HasNextCursor = true
			resp.NextAfterMicro = lastMicro
			resp.NextAfterSeq = 0
			return nil
		}
		resp.CompletedCount = i + 1
	}
	return nil
}

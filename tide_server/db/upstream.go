package db

import (
	"database/sql"

	"github.com/google/uuid"
)

type Upstream struct {
	Id       int    `json:"id"`
	Username string `json:"username"`
	Password string `json:"password"`
	Url      string `json:"url"`
}

func GetUpstreams() ([]Upstream, error) {
	return queryAll(TideDB, func(rows *sql.Rows, u *Upstream) error {
		return rows.Scan(&u.Id, &u.Username, &u.Password, &u.Url)
	}, `select id, username, password, url from upstreams`)
}

// EditUpstream inserts (when Id==0) or updates an upstream. Empty Password on update keeps
// the stored password; u.Password holds the effective password upon return.
func EditUpstream(up *Upstream) (err error) {
	if up.Id == 0 {
		err = TideDB.QueryRow(
			`insert into upstreams (username, password, url) values ($1,$2,$3) returning id`,
			up.Username, up.Password, up.Url).Scan(&up.Id)
	} else {
		err = TideDB.QueryRow(
			`update upstreams set username=$1, password=case when $2='' then password else $2 end, url=$3 where id=$4 returning password`,
			up.Username, up.Password, up.Url, up.Id).Scan(&up.Password)
	}
	return err
}

// GetUpstreamCursor returns the stored relay log_id and feed cursors for upstreamId.
func GetUpstreamCursor(upstreamId int) (logID uuid.UUID, hasLogID bool, dataCursor, statusCursor int64, err error) {
	var rawLogID uuid.NullUUID
	err = TideDB.QueryRow(
		`select log_id, data_cursor, status_cursor from upstreams where id = $1`,
		upstreamId,
	).Scan(&rawLogID, &dataCursor, &statusCursor)
	if err != nil {
		return uuid.Nil, false, 0, 0, err
	}
	if rawLogID.Valid {
		return rawLogID.UUID, true, dataCursor, statusCursor, nil
	}
	return uuid.Nil, false, dataCursor, statusCursor, nil
}

// SetUpstreamCursor updates the stored relay log_id and feed cursors for upstreamId.
func SetUpstreamCursor(upstreamId int, logID uuid.UUID, dataCursor, statusCursor int64) error {
	_, err := TideDB.Exec(
		`update upstreams set log_id = $2, data_cursor = $3, status_cursor = $4 where id = $1`,
		upstreamId, logID, dataCursor, statusCursor,
	)
	return err
}

// UpstreamScopeTarget identifies one station-level (ItemName == "") or item-level target
// tracked in upstream_sync_scopes for a specific upstream relay link.
type UpstreamScopeTarget struct {
	StationID uuid.UUID
	ItemName  string
}

// UpstreamScopeState records whether historical status and data have been bootstrapped
// for one target on one upstream relay link.
type UpstreamScopeState struct {
	StatusSynced bool
	DataSynced   bool
}

// EnsureUpstreamSyncScopes idempotently creates upstream_sync_scopes for servers upgrading
// from earlier v2 schemas without manual DDL.
func EnsureUpstreamSyncScopes() error {
	_, err := TideDB.Exec(`
		create table if not exists upstream_sync_scopes
		(
			upstream_id   integer not null references upstreams on delete cascade,
			station_id    uuid    not null,
			item_name     varchar not null default '',
			status_synced boolean not null default false,
			data_synced   boolean not null default false,
			primary key (upstream_id, station_id, item_name)
		)`)
	return err
}

// GetUpstreamSyncScopes returns all persisted sync scope states for upstreamId.
func GetUpstreamSyncScopes(upstreamId int) (map[UpstreamScopeTarget]UpstreamScopeState, error) {
	rows, err := TideDB.Query(
		`select station_id, item_name, status_synced, data_synced
		   from upstream_sync_scopes
		  where upstream_id = $1`,
		upstreamId,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	scopes := make(map[UpstreamScopeTarget]UpstreamScopeState)
	for rows.Next() {
		var (
			t UpstreamScopeTarget
			s UpstreamScopeState
		)
		if err = rows.Scan(&t.StationID, &t.ItemName, &s.StatusSynced, &s.DataSynced); err != nil {
			return nil, err
		}
		scopes[t] = s
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return scopes, nil
}

// ResetUpstreamCursorAndClearScopes atomically replaces an upstream's stored log_id/cursors
// and clears its synced scope ledger when the upstream database log_id changes.
func ResetUpstreamCursorAndClearScopes(upstreamId int, logID uuid.UUID, dataCursor, statusCursor int64) error {
	tx, err := TideDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.Exec(`delete from upstream_sync_scopes where upstream_id = $1`, upstreamId); err != nil {
		return err
	}
	if _, err = tx.Exec(
		`update upstreams set log_id = $2, data_cursor = $3, status_cursor = $4 where id = $1`,
		upstreamId, logID, dataCursor, statusCursor,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteUpstreamSyncScopes removes revoked or deleted targets from upstream_sync_scopes so
// re-granting them later automatically triggers a fresh scoped backfill.
func DeleteUpstreamSyncScopes(upstreamId int, targets []UpstreamScopeTarget) error {
	if len(targets) == 0 {
		return nil
	}
	stationIDs := make([]string, len(targets))
	itemNames := make([]string, len(targets))
	for i, t := range targets {
		stationIDs[i] = t.StationID.String()
		itemNames[i] = t.ItemName
	}
	_, err := TideDB.Exec(`
		delete from upstream_sync_scopes s
		 using unnest($2::uuid[], $3::varchar[]) as u(station_id, item_name)
		 where s.upstream_id = $1
		   and s.station_id = u.station_id
		   and s.item_name = u.item_name`,
		upstreamId, stationIDs, itemNames,
	)
	return err
}

// SeedUpstreamSyncScopes idempotently inserts initial scope ledger rows for targets not yet
// recorded. Station-level targets (ItemName == "") always have data_synced = true.
func SeedUpstreamSyncScopes(upstreamId int, targets []UpstreamScopeTarget, statusSynced, dataSynced bool) error {
	if len(targets) == 0 {
		return nil
	}
	stationIDs := make([]string, len(targets))
	itemNames := make([]string, len(targets))
	for i, t := range targets {
		stationIDs[i] = t.StationID.String()
		itemNames[i] = t.ItemName
	}
	_, err := TideDB.Exec(`
		insert into upstream_sync_scopes (upstream_id, station_id, item_name, status_synced, data_synced)
		select $1, u.station_id, u.item_name, $4, ($5 or u.item_name = '')
		  from unnest($2::uuid[], $3::varchar[]) as u(station_id, item_name)
		on conflict (upstream_id, station_id, item_name) do nothing`,
		upstreamId, stationIDs, itemNames, statusSynced, dataSynced,
	)
	return err
}

// DelUpstream deletes upstream links, deletes upstream stations without other upstreams,
// and removes the upstream row.
func DelUpstream(id int) ([]uuid.UUID, error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	_, err = tx.Exec(`delete from upstream_stations where upstream_id=$1`, id)
	if err != nil {
		return nil, err
	}
	ds, err := queryAll(tx, func(rows *sql.Rows, id *uuid.UUID) error {
		return rows.Scan(id)
	}, `delete from stations where upstream=true and id not in (select station_id from upstream_stations) returning id`)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec("delete from upstreams where id=$1", id)
	if err != nil {
		return nil, err
	}
	return ds, tx.Commit()
}

func GetStationsByUpstreamId(upId int) ([]Station, error) {
	return queryAll(TideDB, func(rows *sql.Rows, s *Station) error {
		return rows.Scan(&s.Id, &s.Identifier, &s.Name, &s.IpAddr, &s.Location, &s.Partner, &s.Cameras, &s.Status, &s.StatusChangedAt)
	}, `select id, identifier, name, ip_addr, location, partner, cameras, status, status_changed_at from stations 
inner join upstream_stations on stations.id = upstream_stations.station_id where upstream_stations.upstream_id=$1 and stations.deleted_at is null`, upId)
}

func IsUpstreamStation(stationId uuid.UUID) (upstream bool, err error) {
	err = TideDB.QueryRow("select upstream from stations where id=$1", stationId).Scan(&upstream)
	return upstream, err
}

func GetUpstreamsByStationId(stationId uuid.UUID) ([]Upstream, error) {
	return queryAll(TideDB, func(rows *sql.Rows, u *Upstream) error {
		return rows.Scan(&u.Id, &u.Username, &u.Password, &u.Url)
	}, `select id, username, password, url from upstream_stations join upstreams on upstream_stations.upstream_id = upstreams.id where station_id=$1`, stationId)
}

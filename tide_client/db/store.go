package db

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"

	"tide/internal/common"
	"tide/internal/syncwire"
)

// Sample represents one polled sensor or GPIO observation to record locally.
type Sample struct {
	ItemName   string
	RecordedAt int64    // Unix ms
	Value      *float64 // nil means sampling failed
	IsGPIO     bool
	Detail     string
}

// SyncState mirrors the singleton sync_state row tracking upload progress with the server.
type SyncState struct {
	ClientLogID    string
	ServerLogID    string
	AckedDataSeq   int64
	AckedStatusSeq int64
}

const cleanBatchSize = 1000

// PathFromDSN extracts the directory containing the SQLite database file from a DSN.
// Memory databases (":memory:" or "mode=memory") return ok=false.
func PathFromDSN(dsn string) (dir string, ok bool) {
	path := strings.TrimPrefix(dsn, "file:")
	var params string
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path, params = path[:i], path[i+1:]
	}
	if path == "" || path == ":memory:" {
		return "", false
	}
	for _, param := range strings.Split(params, "&") {
		if param == "mode=memory" {
			return "", false
		}
	}
	return filepath.Dir(path), true
}

// EnsureItems creates missing rows in items and marks GPIO items as NoStatus.
func EnsureItems(itemNames []string, gpioItems map[string]bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, name := range itemNames {
		if _, err = tx.Exec(`insert or ignore into items(name) values (?)`, name); err != nil {
			return err
		}
		if gpioItems[name] {
			if _, err = tx.Exec(`update items set status = ? where name = ? and status = ''`, common.NoStatus, name); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// RecordRound atomically persists one polling round into item_data and emits edge-triggered
// status_events only when an item's status changes (ignoring repeated failures and GPIO items).
func RecordRound(samples []Sample) (changed bool, err error) {
	if len(samples) == 0 {
		return false, nil
	}

	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, s := range samples {
		val := s.Value
		detail := s.Detail
		if val != nil && (math.IsNaN(*val) || math.IsInf(*val, 0)) {
			slog.Warn("Discarding non-finite reading", "item_name", s.ItemName, "value", *val)
			val = nil
			if detail == "" {
				detail = "non-finite"
			}
		}

		var (
			itemID    int64
			curStatus string
		)
		err = tx.QueryRow(`select id, status from items where name = ?`, s.ItemName).Scan(&itemID, &curStatus)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err = tx.Exec(`insert or ignore into items(name) values (?)`, s.ItemName); err != nil {
				return false, err
			}
			err = tx.QueryRow(`select id, status from items where name = ?`, s.ItemName).Scan(&itemID, &curStatus)
		}
		if err != nil {
			return false, err
		}

		if !s.IsGPIO {
			nextStatus := common.Normal
			nextDetail := ""
			if val == nil {
				nextStatus = common.Abnormal
				nextDetail = detail
			}
			if curStatus != nextStatus {
				if _, err = tx.Exec(
					`insert into status_events(item_id, changed_at, status, detail) values (?, ?, ?, ?)`,
					itemID, s.RecordedAt, nextStatus, nextDetail,
				); err != nil {
					return false, err
				}
				if _, err = tx.Exec(
					`update items set status = ?, status_changed_at = ? where id = ?`,
					nextStatus, s.RecordedAt, itemID,
				); err != nil {
					return false, err
				}
				changed = true
			}
		} else if curStatus != common.NoStatus {
			if _, err = tx.Exec(
				`update items set status = ?, status_changed_at = ? where id = ?`,
				common.NoStatus, s.RecordedAt, itemID,
			); err != nil {
				return false, err
			}
		}

		if val != nil {
			if _, err = tx.Exec(
				`insert into item_data(item_id, recorded_at, value) values (?, ?, ?)`,
				itemID, s.RecordedAt, *val,
			); err != nil {
				return false, err
			}
			changed = true
		}
	}

	if err = tx.Commit(); err != nil {
		return false, err
	}
	return changed, nil
}

// GetSyncState returns the singleton sync_state row.
func GetSyncState() (SyncState, error) {
	var s SyncState
	err := db.QueryRow(
		`select client_log_id, server_log_id, acked_data_seq, acked_status_seq from sync_state where id = 1`,
	).Scan(&s.ClientLogID, &s.ServerLogID, &s.AckedDataSeq, &s.AckedStatusSeq)
	return s, err
}

// ReconcileSyncState updates sync_state using the server's HelloAck response.
// If the server's log_id changed (e.g. server DB rebuilt), cursors reset to the server's ack values.
// Otherwise, cursors move backward via min() if the server rolled back to an older backup.
func ReconcileSyncState(serverLogID string, serverDataSeq, serverStatusSeq int64) (SyncState, error) {
	tx, err := db.Begin()
	if err != nil {
		return SyncState{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var s SyncState
	if err = tx.QueryRow(
		`select client_log_id, server_log_id, acked_data_seq, acked_status_seq from sync_state where id = 1`,
	).Scan(&s.ClientLogID, &s.ServerLogID, &s.AckedDataSeq, &s.AckedStatusSeq); err != nil {
		return SyncState{}, err
	}

	if s.ServerLogID == "" || s.ServerLogID != serverLogID {
		s.ServerLogID = serverLogID
		s.AckedDataSeq = serverDataSeq
		s.AckedStatusSeq = serverStatusSeq
	} else {
		if serverDataSeq < s.AckedDataSeq {
			s.AckedDataSeq = serverDataSeq
		}
		if serverStatusSeq < s.AckedStatusSeq {
			s.AckedStatusSeq = serverStatusSeq
		}
	}

	if _, err = tx.Exec(
		`update sync_state set server_log_id = ?, acked_data_seq = ?, acked_status_seq = ? where id = 1`,
		s.ServerLogID, s.AckedDataSeq, s.AckedStatusSeq,
	); err != nil {
		return SyncState{}, err
	}
	return s, tx.Commit()
}

// SaveAck persists monotonically increasing server-acknowledged sequence watermarks.
func SaveAck(ackedDataSeq, ackedStatusSeq int64) error {
	_, err := db.Exec(
		`update sync_state
		    set acked_data_seq = max(acked_data_seq, ?),
		        acked_status_seq = max(acked_status_seq, ?)
		  where id = 1`,
		ackedDataSeq, ackedStatusSeq,
	)
	return err
}

// ReadNextBatch reads up to limit unacknowledged rows from item_data and status_events.
// DataMaxSeq and StatusMaxSeq never drop below afterDataSeq / afterStatusSeq when a table has no new rows.
func ReadNextBatch(afterDataSeq, afterStatusSeq int64, limit int) (syncwire.Batch, error) {
	if limit <= 0 {
		limit = 500
	}
	batch := syncwire.Batch{
		DataMaxSeq:   afterDataSeq,
		StatusMaxSeq: afterStatusSeq,
	}

	dataRows, err := db.Query(`
		select d.seq, i.name, d.recorded_at, d.value
		  from item_data d
		  join items i on i.id = d.item_id
		 where d.seq > ?
		 order by d.seq asc
		 limit ?`, afterDataSeq, limit+1)
	if err != nil {
		return syncwire.Batch{}, err
	}
	colIdx := make(map[string]int)
	scannedData := 0
	for dataRows.Next() {
		var (
			seq      int64
			itemName string
			ts       int64
			val      float64
		)
		if err = dataRows.Scan(&seq, &itemName, &ts, &val); err != nil {
			_ = dataRows.Close()
			return syncwire.Batch{}, err
		}
		if scannedData == limit {
			batch.DataHasMore = true
			break
		}
		scannedData++
		batch.DataMaxSeq = seq
		idx, ok := colIdx[itemName]
		if !ok {
			idx = len(batch.Columns)
			colIdx[itemName] = idx
			batch.Columns = append(batch.Columns, syncwire.DataColumn{ItemName: itemName})
		}
		batch.Columns[idx].Timestamps = append(batch.Columns[idx].Timestamps, ts)
		batch.Columns[idx].Values = append(batch.Columns[idx].Values, val)
	}
	if err = dataRows.Err(); err != nil {
		_ = dataRows.Close()
		return syncwire.Batch{}, err
	}
	_ = dataRows.Close()

	statusRows, err := db.Query(`
		select e.seq, i.name, e.changed_at, e.status, e.detail
		  from status_events e
		  join items i on i.id = e.item_id
		 where e.seq > ?
		 order by e.seq asc
		 limit ?`, afterStatusSeq, limit+1)
	if err != nil {
		return syncwire.Batch{}, err
	}
	defer func() { _ = statusRows.Close() }()

	scannedStatus := 0
	for statusRows.Next() {
		var (
			seq int64
			ev  syncwire.StatusEvent
		)
		if err = statusRows.Scan(&seq, &ev.ItemName, &ev.ChangedAt, &ev.Status, &ev.Detail); err != nil {
			return syncwire.Batch{}, err
		}
		if scannedStatus == limit {
			batch.StatusHasMore = true
			break
		}
		scannedStatus++
		batch.StatusMaxSeq = seq
		batch.StatusEvents = append(batch.StatusEvents, ev)
	}
	if err = statusRows.Err(); err != nil {
		return syncwire.Batch{}, err
	}
	return batch, nil
}

// CleanOutdated deletes acknowledged rows in item_data and status_events older than cutoffMs.
// Unacked rows (seq > acked_*_seq) and items / sync_state rows are never deleted.
func CleanOutdated(cutoffMs int64) (deletedData, deletedStatus int64, err error) {
	state, err := GetSyncState()
	if err != nil {
		return 0, 0, fmt.Errorf("read sync_state: %w", err)
	}
	deletedData, err = cleanTableInBatches(
		`delete from item_data where seq in (select seq from item_data where recorded_at < ? and seq <= ? limit ?)`,
		cutoffMs, state.AckedDataSeq,
	)
	if err != nil {
		return deletedData, 0, fmt.Errorf("clean item_data: %w", err)
	}
	deletedStatus, err = cleanTableInBatches(
		`delete from status_events where seq in (select seq from status_events where changed_at < ? and seq <= ? limit ?)`,
		cutoffMs, state.AckedStatusSeq,
	)
	if err != nil {
		return deletedData, deletedStatus, fmt.Errorf("clean status_events: %w", err)
	}
	return deletedData, deletedStatus, nil
}

func cleanTableInBatches(query string, cutoffMs, maxSeq int64) (int64, error) {
	var total int64
	for {
		res, err := db.Exec(query, cutoffMs, maxSeq, cleanBatchSize)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < cleanBatchSize {
			return total, nil
		}
	}
}

// GetItemsLatestStatus returns each item's current status from the items table.
func GetItemsLatestStatus() ([]common.ItemStatusStruct, error) {
	rows, err := db.Query(`select name, status, status_changed_at from items where status != '' order by id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []common.ItemStatusStruct
	for rows.Next() {
		var d common.ItemStatusStruct
		if err = rows.Scan(&d.ItemName, &d.Status, &d.ChangedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

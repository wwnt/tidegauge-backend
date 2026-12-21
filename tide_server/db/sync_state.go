package db

import (
	"context"
	"database/sql"
	"time"

	"github.com/google/uuid"
)

// SyncState holds the singleton server-side synchronization identity and config version.
type SyncState struct {
	LogID         uuid.UUID `json:"log_id"`
	ConfigVersion int64     `json:"config_version"`
}

// EnsureSyncState initializes the singleton sync_state row if absent and returns it.
func EnsureSyncState() (SyncState, error) {
	if _, err := TideDB.Exec(
		`insert into sync_state(id, log_id, config_version) values (1, $1, 1) on conflict (id) do nothing`,
		uuid.New(),
	); err != nil {
		return SyncState{}, err
	}
	return GetSyncState()
}

// GetSyncState reads the singleton sync_state row.
func GetSyncState() (SyncState, error) {
	return getSyncStateQuery(TideDB)
}

func getSyncStateQuery(q querier) (SyncState, error) {
	var s SyncState
	err := q.QueryRow(`select log_id, config_version from sync_state where id = 1`).Scan(&s.LogID, &s.ConfigVersion)
	return s, err
}

// BumpConfigVersion increments sync_state.config_version and returns the updated value.
func BumpConfigVersion() (int64, error) {
	if _, err := TideDB.Exec(
		`insert into sync_state(id, log_id, config_version) values (1, $1, 1) on conflict (id) do nothing`,
		uuid.New(),
	); err != nil {
		return 0, err
	}
	var version int64
	err := TideDB.QueryRow(`update sync_state set config_version = config_version + 1 where id = 1 returning config_version`).Scan(&version)
	return version, err
}

// LatestFeedSeqs returns the current consumable maximum item_data.seq (respecting dataDelay)
// and status_events.seq values.
func LatestFeedSeqs(dataDelay time.Duration) (dataSeq int64, statusSeq int64, err error) {
	return latestFeedSeqsQuery(TideDB, dataDelay)
}

// GetSyncStateAndLatestSeqs reads sync_state and consumable feed sequence watermarks inside a
// single REPEATABLE READ snapshot so callers never observe a torn log_id/seq pair.
func GetSyncStateAndLatestSeqs(dataDelay time.Duration) (state SyncState, dataSeq int64, statusSeq int64, err error) {
	tx, err := TideDB.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return SyncState{}, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	state, err = getSyncStateQuery(tx)
	if err != nil {
		return SyncState{}, 0, 0, err
	}
	dataSeq, statusSeq, err = latestFeedSeqsQuery(tx, dataDelay)
	if err != nil {
		return SyncState{}, 0, 0, err
	}
	return state, dataSeq, statusSeq, nil
}

func latestFeedSeqsQuery(q querier, dataDelay time.Duration) (dataSeq int64, statusSeq int64, err error) {
	if dataDelay > 0 {
		cutoff := time.Now().UTC().Add(-dataDelay)
		var barrier sql.NullInt64
		if err = q.QueryRow(
			`select min(seq) from item_data where recorded_at > $1`,
			cutoff,
		).Scan(&barrier); err != nil {
			return 0, 0, err
		}
		if barrier.Valid {
			dataSeq = barrier.Int64 - 1
		} else if err = q.QueryRow(`select coalesce(max(seq), 0) from item_data`).Scan(&dataSeq); err != nil {
			return 0, 0, err
		}
	} else {
		if err = q.QueryRow(`select coalesce(max(seq), 0) from item_data`).Scan(&dataSeq); err != nil {
			return 0, 0, err
		}
	}
	if err = q.QueryRow(`select coalesce(max(seq), 0) from status_events`).Scan(&statusSeq); err != nil {
		return 0, 0, err
	}
	return dataSeq, statusSeq, nil
}

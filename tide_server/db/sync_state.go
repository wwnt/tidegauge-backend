package db

import (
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
	var s SyncState
	err := TideDB.QueryRow(`select log_id, config_version from sync_state where id = 1`).Scan(&s.LogID, &s.ConfigVersion)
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

// LatestFeedSeqs returns the current maximum item_data.seq and status_events.seq values.
func LatestFeedSeqs() (dataSeq int64, statusSeq int64, err error) {
	if err = TideDB.QueryRow(`select coalesce(max(seq), 0) from item_data`).Scan(&dataSeq); err != nil {
		return 0, 0, err
	}
	if err = TideDB.QueryRow(`select coalesce(max(seq), 0) from status_events`).Scan(&statusSeq); err != nil {
		return 0, 0, err
	}
	return dataSeq, statusSeq, nil
}

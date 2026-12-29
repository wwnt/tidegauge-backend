package db

import (
	"context"
	"database/sql"
	"time"

	"tide/internal/common"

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
		// Use a per-item lateral lookup so Postgres probes item_data_pkey (item_id, recorded_at)
		// for only the recent delay window instead of scanning the entire item_data table.
		if err = q.QueryRow(
			`select min(t.min_seq)
			   from items i
			   cross join lateral (
			       select min(d.seq) as min_seq
			         from item_data d
			        where d.item_id = i.id and d.recorded_at > $1
			   ) t`,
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

// RelayConfigData holds a snapshot-consistent view of server configuration, sequence watermarks,
// available items, and caller permissions read inside a single REPEATABLE READ read-only transaction.
type RelayConfigData struct {
	SyncState       SyncState
	LatestDataSeq   int64
	LatestStatusSeq int64
	Stations        []StationFullInfo
	DeviceRecords   []DeviceRecord
	Available       []common.StationItemStruct
	Permitted       map[uuid.UUID]map[string]struct{}
}

// QueryRelayConfigSnapshot loads all metadata required by GET /relay/config inside a single
// REPEATABLE READ read-only transaction so stations, items, permissions, available flags,
// config_version, and feed sequence watermarks are mutually consistent.
func QueryRelayConfigSnapshot(username string, isAdmin bool, dataDelay time.Duration) (RelayConfigData, error) {
	tx, err := TideDB.BeginTx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return RelayConfigData{}, err
	}
	defer func() { _ = tx.Rollback() }()

	state, err := getSyncStateQuery(tx)
	if err != nil {
		return RelayConfigData{}, err
	}
	latestDataSeq, latestStatusSeq, err := latestFeedSeqsQuery(tx, dataDelay)
	if err != nil {
		return RelayConfigData{}, err
	}

	stations, err := queryAll(tx, func(rows *sql.Rows, s *Station) error {
		return rows.Scan(&s.Id, &s.Identifier, &s.Name, &s.IpAddr, &s.Location, &s.Partner, &s.Cameras, &s.Status, &s.StatusChangedAt, &s.Upstream)
	}, `select id, identifier, name, ip_addr, location, partner, cameras, status, status_changed_at, upstream
	      from stations
	     where deleted_at is null`)
	if err != nil {
		return RelayConfigData{}, err
	}

	devices, err := queryAll(tx, func(rows *sql.Rows, d *Device) error {
		return rows.Scan(&d.StationId, &d.Name, &d.Specs, &d.LastMaintenance)
	}, `select d.station_id, d.name, d.specs, d.last_maintenance
	      from devices d
	      join stations s on s.id = d.station_id
	     where s.deleted_at is null`)
	if err != nil {
		return RelayConfigData{}, err
	}
	devicesByStation := make(map[uuid.UUID][]Device, len(stations))
	for _, d := range devices {
		devicesByStation[d.StationId] = append(devicesByStation[d.StationId], d)
	}

	items, err := queryAll(tx, func(rows *sql.Rows, i *Item) error {
		return rows.Scan(&i.Id, &i.StationId, &i.Name, &i.Type, &i.DeviceName, &i.Status, &i.StatusChangedAt, &i.Available)
	}, `select i.id, i.station_id, i.name, i.type, coalesce(i.device_name, ''), i.status, i.status_changed_at, i.available!=''
	      from items i
	      join stations s on s.id = i.station_id
	     where i.deleted_at is null and s.deleted_at is null`)
	if err != nil {
		return RelayConfigData{}, err
	}
	itemsByStation := make(map[uuid.UUID][]Item, len(stations))
	var available []common.StationItemStruct
	for _, it := range items {
		itemsByStation[it.StationId] = append(itemsByStation[it.StationId], it)
		if it.Available {
			available = append(available, common.StationItemStruct{
				StationId: it.StationId,
				ItemName:  it.Name,
			})
		}
	}

	stationsFull := make([]StationFullInfo, 0, len(stations))
	for _, st := range stations {
		stationsFull = append(stationsFull, StationFullInfo{
			Station: st,
			Devices: devicesByStation[st.Id],
			Items:   itemsByStation[st.Id],
		})
	}

	deviceRecords, err := queryAll(tx, func(rows *sql.Rows, dr *DeviceRecord) error {
		return rows.Scan(&dr.Id, &dr.StationId, &dr.DeviceName, &dr.Record, &dr.CreatedAt, &dr.UpdatedAt, &dr.Version)
	}, `select id, station_id, device_name, record, created_at, updated_at, version
	      from device_record
	     where station_id in (select id from stations where deleted_at is null)`)
	if err != nil {
		return RelayConfigData{}, err
	}

	var permitted map[uuid.UUID]map[string]struct{}
	if !isAdmin {
		permitted, err = loadPermittedTargetsTx(tx, username)
		if err != nil {
			return RelayConfigData{}, err
		}
	}

	return RelayConfigData{
		SyncState:       state,
		LatestDataSeq:   latestDataSeq,
		LatestStatusSeq: latestStatusSeq,
		Stations:        stationsFull,
		DeviceRecords:   deviceRecords,
		Available:       available,
		Permitted:       permitted,
	}, nil
}

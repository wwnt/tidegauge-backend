package db

import (
	"database/sql"
	"errors"
	"time"

	"tide/internal/common"
	"tide/internal/custype"

	"github.com/google/uuid"
)

// GetItemsLatest fills itemsLatest with the latest recorded_at timestamp for each requested item name.
func GetItemsLatest(stationId uuid.UUID, itemsLatest common.StringMsecMap) error {
	if len(itemsLatest) == 0 {
		return nil
	}
	names := make([]string, 0, len(itemsLatest))
	for name := range itemsLatest {
		names = append(names, name)
	}
	rows, err := TideDB.Query(`
		select i.name,
		       (select d.recorded_at from item_data d where d.item_id = i.id order by d.recorded_at desc limit 1)
		  from items i
		 where i.station_id = $1
		   and i.name = any($2::varchar[])`,
		stationId, names,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			name string
			t    sql.NullTime
		)
		if err = rows.Scan(&name, &t); err != nil {
			return err
		}
		if t.Valid {
			itemsLatest[name] = custype.ToUnixMs(t.Time)
		}
	}
	return rows.Err()
}

// GetDataHistory queries item_data for (stationId, itemName) over (start, end).
// When start == 0 && end == 0, it returns the single latest point if available.
func GetDataHistory(stationId uuid.UUID, itemName string, start, end custype.UnixMs) ([]common.DataTimeStruct, error) {
	scan := func(rows *sql.Rows, d *common.DataTimeStruct) error {
		return rows.Scan(&d.Millisecond, &d.Value)
	}
	if start == 0 && end == 0 {
		return queryAll(TideDB, scan, `
			select d.recorded_at, d.value
			  from item_data d
			  join items i on i.id = d.item_id
			 where i.station_id = $1 and i.name = $2
			 order by d.recorded_at desc
			 limit 1`, stationId, itemName)
	}
	if end == 0 {
		return queryAll(TideDB, scan, `
			select d.recorded_at, d.value
			  from item_data d
			  join items i on i.id = d.item_id
			 where i.station_id = $1 and i.name = $2 and d.recorded_at > $3
			 order by d.recorded_at`, stationId, itemName, start)
	}
	return queryAll(TideDB, scan, `
		select d.recorded_at, d.value
		  from item_data d
		  join items i on i.id = d.item_id
		 where i.station_id = $1 and i.name = $2 and d.recorded_at > $3 and d.recorded_at < $4
		 order by d.recorded_at`, stationId, itemName, start, end)
}

// GetDataHistoryByItemID queries item_data directly by numeric item ID.
func GetDataHistoryByItemID(itemID int, start, end custype.UnixMs) ([]common.DataTimeStruct, error) {
	scan := func(rows *sql.Rows, d *common.DataTimeStruct) error {
		return rows.Scan(&d.Millisecond, &d.Value)
	}
	if start == 0 && end == 0 {
		return queryAll(TideDB, scan, `
			select recorded_at, value
			  from item_data
			 where item_id = $1
			 order by recorded_at desc
			 limit 1`, itemID)
	}
	if end == 0 {
		return queryAll(TideDB, scan, `
			select recorded_at, value
			  from item_data
			 where item_id = $1 and recorded_at > $2
			 order by recorded_at`, itemID, start)
	}
	return queryAll(TideDB, scan, `
		select recorded_at, value
		  from item_data
		 where item_id = $1 and recorded_at > $2 and recorded_at < $3
		 order by recorded_at`, itemID, start, end)
}

// SaveDataHistory persists a single sample point via the unified Ingest path.
func SaveDataHistory(stationId uuid.UUID, itemName string, itemValue float64, tm time.Time) (int64, error) {
	res, err := Ingest([]IngestPoint{{
		StationID:  stationId,
		ItemName:   itemName,
		RecordedAt: tm,
		Value:      itemValue,
	}}, nil, nil, nil)
	if err != nil {
		return 0, err
	}
	return int64(len(res.DataPoints)), nil
}

func GetLatestDataTime(stationId uuid.UUID, itemName string) (ts custype.UnixMs, err error) {
	err = TideDB.QueryRow(`
		select d.recorded_at
		  from item_data d
		  join items i on i.id = d.item_id
		 where i.station_id = $1 and i.name = $2
		 order by d.recorded_at desc
		 limit 1`, stationId, itemName).Scan(&ts)
	if err != nil && errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return ts, err
}

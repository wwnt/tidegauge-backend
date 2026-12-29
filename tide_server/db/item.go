package db

import (
	"database/sql"
	"strconv"

	"tide/internal/common"
	"tide/internal/custype"

	"github.com/google/uuid"
)

type Item struct {
	Id              int            `json:"id"`
	StationId       uuid.UUID      `json:"station_id" binding:"required"`
	Name            string         `json:"name" binding:"max=20"`
	Type            string         `json:"type"`
	DeviceName      string         `json:"device_name"`
	Status          common.Status  `json:"status"`
	StatusChangedAt custype.UnixMs `json:"status_changed_at"`
	Available       bool           `json:"available"`
}

func nullIfEmpty(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func GetItems(stationId uuid.UUID) ([]Item, error) {
	scan := func(rows *sql.Rows, i *Item) error {
		return rows.Scan(&i.Id, &i.StationId, &i.Name, &i.Type, &i.DeviceName, &i.Status, &i.StatusChangedAt, &i.Available)
	}
	if stationId == uuid.Nil {
		return queryAll(TideDB, scan,
			`select id, station_id, name, type, coalesce(device_name, ''), status, status_changed_at, available!=''
			   from items
			  where deleted_at is null`)
	}
	return queryAll(TideDB, scan,
		`select id, station_id, name, type, coalesce(device_name, ''), status, status_changed_at, available!=''
		   from items
		  where station_id=$1 and deleted_at is null`, stationId)
}

// GetItemByID returns an item by its numeric ID, including soft-deleted historical items.
func GetItemByID(id int) (Item, error) {
	var i Item
	err := TideDB.QueryRow(
		`select id, station_id, name, type, coalesce(device_name, ''), status, status_changed_at, available!=''
		   from items where id = $1`, id,
	).Scan(&i.Id, &i.StationId, &i.Name, &i.Type, &i.DeviceName, &i.Status, &i.StatusChangedAt, &i.Available)
	return i, err
}

func EditItem(i Item) error {
	_, err := TideDB.Exec(`
		with latestStatus as (
			(select status, changed_at
			   from status_events
			  where station_id = $1 and item_name = $2
			  order by changed_at desc, seq desc limit 1)
			union all
			(select ''::varchar, 'epoch'::timestamptz)
			order by changed_at desc limit 1
		)
		insert into items(station_id, name, type, device_name, available, status, status_changed_at, deleted_at)
		values ($1, $2, $3, $4, hstore('0', NULL), (select status from latestStatus), (select changed_at from latestStatus), null)
		on conflict (station_id, name) do update
		   set type = excluded.type,
		       device_name = excluded.device_name,
		       available = hstore('0', NULL),
		       deleted_at = null`,
		i.StationId, i.Name, i.Type, nullIfEmpty(i.DeviceName),
	)
	return err
}

func SyncItem(i Item) (int64, error) {
	res, err := TideDB.Exec(`
		with latestStatus as (
			(select status, changed_at
			   from status_events
			  where station_id = $1 and item_name = $2
			  order by changed_at desc, seq desc limit 1)
			union all
			(select ''::varchar, 'epoch'::timestamptz)
			order by changed_at desc limit 1
		)
		insert into items(station_id, name, type, device_name, status, status_changed_at, deleted_at)
		values ($1, $2, $3, $4, (select status from latestStatus), (select changed_at from latestStatus), null)
		on conflict (station_id, name) do update
		   set type = excluded.type,
		       device_name = excluded.device_name,
		       deleted_at = null
		 where items.type != excluded.type
		    or items.device_name is distinct from excluded.device_name
		    or items.deleted_at is not null`,
		i.StationId, i.Name, i.Type, nullIfEmpty(i.DeviceName),
	)
	return checkResult(res, err)
}

// EnsureItemNoStatus sets a GPIO item's status to NoStatus if it has not been initialized yet.
func EnsureItemNoStatus(stationId uuid.UUID, name string) (int64, error) {
	res, err := TideDB.Exec(
		`update items set status = $3 where station_id = $1 and name = $2 and status = ''`,
		stationId, name, common.NoStatus,
	)
	return checkResult(res, err)
}

// DelItem soft-deletes an item so historical item_data rows referencing items(id) remain intact.
func DelItem(stationId uuid.UUID, name string) (int64, error) {
	res, err := TideDB.Exec(
		`update items
		    set deleted_at = now(), device_name = null, available = ''
		  where station_id=$1 and name=$2 and deleted_at is null`,
		stationId, name,
	)
	return checkResult(res, err)
}

func GetAvailableItems() ([]common.StationItemStruct, error) {
	return queryAll(TideDB, scanStationItem, `select station_id, name from items where available != '' and deleted_at is null`)
}

func scanStationItem(rows *sql.Rows, s *common.StationItemStruct) error {
	return rows.Scan(&s.StationId, &s.ItemName)
}

func UpdateAvailableItems(upstreamId int, newAvail common.UUIDStringsMap) (int64, error) {
	var n int64
	var err error
	tx, err := TideDB.Begin()
	if err != nil {
		return n, err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	oldItems, err := queryAll(tx, scanStationItem,
		`select station_id, name from items
		  where available ? $1
		    and deleted_at is null
		    and station_id in (select station_id from upstream_stations where upstream_id=$2)`,
		strconv.Itoa(upstreamId), upstreamId)
	if err != nil {
		return n, err
	}
	old := make(map[common.StationItemStruct]struct{}, len(oldItems))
	for _, s := range oldItems {
		old[s] = struct{}{}
	}
	for stationId, items := range newAvail {
		for _, itemName := range items {
			key := common.StationItemStruct{StationId: stationId, ItemName: itemName}
			if _, ok := old[key]; ok {
				delete(old, key)
			} else {
				if err = addAvailableTx(tx, stationId, itemName, upstreamId); err != nil {
					return n, err
				}
				n++
			}
		}
	}
	for s := range old {
		if err = removeAvailableTx(tx, s.StationId, s.ItemName, upstreamId); err != nil {
			return n, err
		}
		n++
	}
	return n, tx.Commit()
}

func addAvailableTx(tx *sql.Tx, stationId uuid.UUID, itemName string, upstreamId int) error {
	_, err := tx.Exec(
		`update items set available = items.available || hstore($3, NULL)
		  where station_id=$1 and name=$2 and deleted_at is null`,
		stationId, itemName, strconv.Itoa(upstreamId),
	)
	return err
}

func removeAvailableTx(tx *sql.Tx, stationId uuid.UUID, itemName string, upstreamId int) error {
	_, err := tx.Exec(
		`update items set available = delete(available, $3) where station_id=$1 and name=$2`,
		stationId, itemName, strconv.Itoa(upstreamId),
	)
	return err
}

func RemoveAvailableByUpstreamId(upstreamId int) (int64, error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`update items set available = delete(available, $2)
		  where available ? $2
		    and station_id in (select station_id from upstream_stations where upstream_id=$1)`,
		upstreamId, strconv.Itoa(upstreamId),
	)
	n, err := checkResult(res, err)
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

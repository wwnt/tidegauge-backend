package db

import (
	"database/sql"
	"encoding/json"
	"errors"

	"tide/internal/common"
	"tide/internal/custype"

	"github.com/google/uuid"
)

type Station struct {
	Id              uuid.UUID       `json:"id,omitempty"`
	Identifier      string          `json:"identifier,omitempty" binding:"required"`
	Name            string          `json:"name,omitempty"`
	IpAddr          string          `json:"ip_addr,omitempty"`
	Location        json.RawMessage `json:"location,omitempty"`
	Partner         json.RawMessage `json:"partner,omitempty"`
	Cameras         json.RawMessage `json:"cameras,omitempty"`
	Status          common.Status   `json:"status,omitempty"`
	StatusChangedAt custype.UnixMs  `json:"status_changed_at,omitempty"`
	Upstream        bool            `json:"upstream"`
}

// PublicStation contains only non-sensitive station metadata safe for unauthenticated callers.
type PublicStation struct {
	Id       uuid.UUID       `json:"id"`
	Name     string          `json:"name"`
	Location json.RawMessage `json:"location"`
}

// ErrStationIdentifierExists indicates that a non-deleted local station already uses identifier.
var ErrStationIdentifierExists = errors.New("already has the same identifier")

func GetLocalStationIdByIdentifier(identifier string) (uuid.UUID, error) {
	var stationId uuid.UUID
	err := TideDB.QueryRow(`select id from stations where identifier=$1 and upstream=false and deleted_at is null`, identifier).Scan(&stationId)
	return stationId, err
}

// GetLocalStationAuthByIdentifier returns a local station's ID and optional sync_token.
func GetLocalStationAuthByIdentifier(identifier string) (stationId uuid.UUID, syncToken string, err error) {
	err = TideDB.QueryRow(
		`select id, sync_token from stations where identifier=$1 and upstream=false and deleted_at is null`,
		identifier,
	).Scan(&stationId, &syncToken)
	return stationId, syncToken, err
}

// SetStationSyncToken updates the station-sync bearer token for a local station.
func SetStationSyncToken(stationID uuid.UUID, token string) error {
	_, err := TideDB.Exec(`update stations set sync_token=$2 where id=$1 and upstream=false`, stationID, token)
	return err
}

func GetStations() ([]Station, error) {
	return queryAll(TideDB, func(rows *sql.Rows, s *Station) error {
		return rows.Scan(&s.Id, &s.Identifier, &s.Name, &s.IpAddr, &s.Location, &s.Partner, &s.Cameras, &s.Status, &s.StatusChangedAt, &s.Upstream)
	}, `select id, identifier, name, ip_addr, location, partner, cameras, status, status_changed_at, upstream from stations where deleted_at is null`)
}

func GetPublicStations() ([]PublicStation, error) {
	return queryAll(TideDB, func(rows *sql.Rows, s *PublicStation) error {
		return rows.Scan(&s.Id, &s.Name, &s.Location)
	}, `select id, name, location from stations where deleted_at is null order by name, id`)
}

func GetStationByID(id uuid.UUID) (Station, error) {
	var s Station
	err := TideDB.QueryRow(
		`select id, identifier, name, ip_addr, location, partner, cameras, status, status_changed_at, upstream from stations where id=$1 and deleted_at is null`,
		id,
	).Scan(&s.Id, &s.Identifier, &s.Name, &s.IpAddr, &s.Location, &s.Partner, &s.Cameras, &s.Status, &s.StatusChangedAt, &s.Upstream)
	return s, err
}

func EditStation(s *Station) (err error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if s.Id == uuid.Nil {
		// create
		var deletedAt any
		if err = tx.QueryRow(`select id, deleted_at from stations where identifier=$1 and upstream=false`, s.Identifier).Scan(&s.Id, &deletedAt); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if s.Id, err = uuid.NewUUID(); err != nil {
				return err
			}
			_, err = tx.Exec(`insert into stations(id,identifier,name,location,partner,upstream) VALUES ($1,$2,$3,coalesce($4,'null'::jsonb),coalesce($5,'null'::jsonb),false)`, s.Id, s.Identifier, s.Name, s.Location, s.Partner)
		} else {
			if deletedAt == nil {
				return ErrStationIdentifierExists
			}
			_, err = tx.Exec(`update stations set name=$2,location=coalesce($3,'null'::jsonb),partner=coalesce($4,'null'::jsonb),upstream=false,deleted_at=null where id=$1`, s.Id, s.Name, s.Location, s.Partner)
		}
	} else {
		// update
		if err = tx.QueryRow("select upstream from stations where id=$1 and deleted_at is null", s.Id).Scan(&s.Upstream); err != nil {
			return err
		}
		if !s.Upstream {
			_, err = tx.Exec(`update stations set name=$2,location=coalesce($3,'null'::jsonb),partner=coalesce($4,'null'::jsonb) where id=$1`, s.Id, s.Name, s.Location, s.Partner)
		} else {
			_, err = tx.Exec(`update stations set name=$2,partner=coalesce($3,'null'::jsonb) where id=$1`, s.Id, s.Name, s.Partner)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// SyncStation creates or updates an upstream station and registers its link in upstream_stations.
// Local active stations (upstream=false and deleted_at is null) are left untouched to avoid
// mutual-upstream loops taking over a local station.
func SyncStation(upstreamId int, s Station) (int64, error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`insert into stations(id,identifier,name,location,upstream) VALUES ($1,$2,$3,coalesce($4,'null'::jsonb),true) on conflict (id)
do update set identifier=excluded.identifier, name=excluded.name, location=excluded.location, upstream=true, deleted_at=null
where (stations.upstream=true or stations.deleted_at is not null)
  and (stations.identifier!=excluded.identifier or stations.name!=excluded.name or stations.location!=excluded.location or stations.upstream!=true or stations.deleted_at is not null)`,
		s.Id, s.Identifier, s.Name, s.Location)
	n, err := checkResult(res, err)
	if err != nil {
		return 0, err
	}

	_, err = tx.Exec(`insert into upstream_stations(upstream_id, station_id)
select $1, id from stations where id=$2 and upstream=true on conflict do nothing`, upstreamId, s.Id)
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func SyncStationCannotEdit(id uuid.UUID, cameras json.RawMessage) (int64, error) {
	res, err := TideDB.Exec("update stations set cameras=coalesce($2,'null'::jsonb) where id=$1 and (cameras!=coalesce($2,'null'::jsonb))", id, cameras)
	return checkResult(res, err)
}

func EditStationNotSync(id uuid.UUID, ip string) (err error) {
	_, err = TideDB.Exec("update stations set ip_addr=$2 where id=$1", id, ip)
	return err
}

func DelLocalStation(id uuid.UUID) (int64, error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	n, err := checkResult(
		tx.Exec("update stations set deleted_at=now() where id = $1 and upstream=false and deleted_at is null", id),
	)
	if err != nil || n == 0 {
		return n, err
	}
	if _, err = tx.Exec("update items set deleted_at=now(), device_name=null, available='' where station_id = $1 and deleted_at is null", id); err != nil {
		return 0, err
	}
	if _, err = tx.Exec("delete from devices where station_id = $1", id); err != nil {
		return 0, err
	}
	err = tx.Commit()
	return n, err
}

// DelUpstreamStation removes stationId from upstream_stations and deletes the station
// if it is marked upstream=true and has no remaining upstreams.
func DelUpstreamStation(upstreamId int, stationId uuid.UUID) (int64, error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	_, err = tx.Exec(`delete from upstream_stations where upstream_id=$1 and station_id=$2`, upstreamId, stationId)
	if err != nil {
		return 0, err
	}
	n, err := checkResult(
		tx.Exec(`delete from stations where id=$1 and upstream=true and id not in (select station_id from upstream_stations)`, stationId),
	)
	if err != nil {
		return 0, err
	}
	err = tx.Commit()
	return n, err
}

type StationFullInfo struct {
	Station
	Items   []Item   `json:"items,omitempty"`
	Devices []Device `json:"devices,omitempty"`
}

func GetStationsFullInfo() ([]StationFullInfo, error) {
	ss, err := GetStations()
	if err != nil {
		return nil, err
	}
	var stationsFull []StationFullInfo
	for _, s := range ss {
		ds, err := GetDevices(s.Id)
		if err != nil {
			return nil, err
		}
		is, err := GetItems(s.Id)
		if err != nil {
			return nil, err
		}
		stationsFull = append(stationsFull, StationFullInfo{Station: s, Items: is, Devices: ds})
	}
	return stationsFull, err
}

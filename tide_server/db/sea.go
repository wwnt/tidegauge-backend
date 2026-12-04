package db

import (
	"database/sql"
	"strconv"
	"strings"
)

type SeaLevelPoint struct {
	Name  string     `json:"name"`
	Value [3]float64 `json:"value"`
}

func GetSeaLevel() ([]SeaLevelPoint, error) {
	rows, err := TideDB.Query("select code, lat, lon, level from station_sea_level")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var (
		s  SeaLevelPoint
		ss []SeaLevelPoint
	)
	for rows.Next() {
		err = rows.Scan(&s.Name, &s.Value[1], &s.Value[0], &s.Value[2])
		if err != nil {
			return nil, err
		}
		if s.Value[2] != -999 {
			ss = append(ss, s)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return ss, nil
}

type StationSeaLevel struct {
	Code  string
	Lat   float64
	Lon   float64
	Level float64
}

func UpdateSeaLevel(stationsLevel []StationSeaLevel) error {
	tx, err := TideDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// 用 DELETE + 批量 INSERT 替代 TRUNCATE，避免拿 ACCESS EXCLUSIVE 锁阻塞并发读接口。
	if _, err = tx.Exec("delete from station_sea_level"); err != nil {
		return err
	}
	const batchSize = 200
	for start := 0; start < len(stationsLevel); start += batchSize {
		end := start + batchSize
		if end > len(stationsLevel) {
			end = len(stationsLevel)
		}
		batch := stationsLevel[start:end]
		var sb strings.Builder
		sb.WriteString("insert into station_sea_level (code, lat, lon, level) values ")
		args := make([]any, 0, len(batch)*4)
		for i, level := range batch {
			if i > 0 {
				sb.WriteByte(',')
			}
			base := i * 4
			sb.WriteString("($")
			sb.WriteString(strconv.Itoa(base + 1))
			sb.WriteString(",$")
			sb.WriteString(strconv.Itoa(base + 2))
			sb.WriteString(",$")
			sb.WriteString(strconv.Itoa(base + 3))
			sb.WriteString(",$")
			sb.WriteString(strconv.Itoa(base + 4))
			sb.WriteByte(')')
			args = append(args, level.Code, level.Lat, level.Lon, level.Level)
		}
		if _, err = tx.Exec(sb.String(), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type GlossStation struct {
	Id              int     `json:"@_id" xml:"id,attr"`
	Name            string  `json:"name" xml:"name"`
	Country         string  `json:"country" xml:"country"`
	Latitude        float64 `json:"latitude" xml:"latitude"`
	Longitude       float64 `json:"longitude" xml:"longitude"`
	LatestPsmsl     string  `json:"latestPsmsl" xml:"latestPsmsl"`
	LatestPsmslRlr  string  `json:"latestPsmslRlr" xml:"latestPsmslRlr"`
	LatestBodc      string  `json:"latestBodc" xml:"latestBodc"`
	LatestSonel     string  `json:"latestSonel" xml:"latestSonel"`
	LatestJasl      string  `json:"latestJasl" xml:"latestJasl"`
	LatestUhslcFast string  `json:"latestUhslcFast" xml:"latestUhslcFast"`
	LatestVliz      string  `json:"latestVliz" xml:"latestVliz"`
}

type Gloss struct {
	IOCCode     *string `json:"IOC code"`
	PSMSLNumber *int    `json:"PSMSL number"`
}

type GlossData struct {
	Gloss
	GlossStation
}

func GetGlossData() ([]GlossData, error) {
	return queryAll(TideDB, func(rows *sql.Rows, s *GlossData) error {
		return rows.Scan(&s.Id, &s.Name, &s.Country, &s.Latitude, &s.Longitude, &s.LatestPsmsl, &s.LatestPsmslRlr, &s.LatestBodc, &s.LatestSonel, &s.LatestJasl, &s.LatestUhslcFast, &s.LatestVliz, &s.IOCCode, &s.PSMSLNumber)
	}, `SELECT id, name, sga.country, latitude, longitude, latest_psmsl, latest_psmsl_rlr, latest_bodc, latest_sonel, latest_jasl, latest_uhslc_fast, latest_vliz, ioc_code, psmsl_number
FROM station_info_gloss_all sga left join station_info_gloss on sga.name = station_info_gloss.station`)
}

func UpdateStationInfoGlossAll(stations []GlossStation) error {
	tx, err := TideDB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec("delete from station_info_gloss_all"); err != nil {
		return err
	}
	const batchSize = 200
	for start := 0; start < len(stations); start += batchSize {
		end := start + batchSize
		if end > len(stations) {
			end = len(stations)
		}
		batch := stations[start:end]
		var sb strings.Builder
		sb.WriteString("insert into station_info_gloss_all (id, name, country, latitude, longitude, latest_psmsl, latest_psmsl_rlr, latest_bodc, latest_sonel, latest_jasl, latest_uhslc_fast, latest_vliz) values ")
		args := make([]any, 0, len(batch)*12)
		for i, station := range batch {
			if i > 0 {
				sb.WriteByte(',')
			}
			base := i * 12
			sb.WriteByte('(')
			for c := 1; c <= 12; c++ {
				if c > 1 {
					sb.WriteByte(',')
				}
				sb.WriteByte('$')
				sb.WriteString(strconv.Itoa(base + c))
			}
			sb.WriteByte(')')
			args = append(args,
				station.Id, station.Name, station.Country, station.Latitude, station.Longitude,
				station.LatestPsmsl, station.LatestPsmslRlr, station.LatestBodc, station.LatestSonel,
				station.LatestJasl, station.LatestUhslcFast, station.LatestVliz,
			)
		}
		if _, err = tx.Exec(sb.String(), args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type SonelData struct {
	StaId   int      `json:"sta_id"`
	StaName *string  `json:"sta_name"`
	StaAcro *string  `json:"sta_acro"`
	StaType *string  `json:"sta_type"`
	StaEtat *int     `json:"sta_etat"`
	StaPays *string  `json:"sta_pays"`
	StaLon  *float64 `json:"sta_lon"`
	StaLat  *float64 `json:"sta_lat"`
}

func GetSonelData() ([]SonelData, error) {
	return queryAll(TideDB, func(rows *sql.Rows, d *SonelData) error {
		return rows.Scan(&d.StaId, &d.StaName, &d.StaAcro, &d.StaType, &d.StaEtat, &d.StaPays, &d.StaLon, &d.StaLat)
	}, `select sta_id, sta_name, sta_acro, sta_type, sta_etat, sta_pays, sta_lon, sta_lat from station_info_tide`)
}

type PsmslData struct {
	Id          int      `json:"id"`
	StationName *string  `json:"Station Name"`
	Lat         *float64 `json:"Lat"`
	Lon         *float64 `json:"Lon"`
	Coastline   *int     `json:"Coastline"`
	Station     *int     `json:"Station"`
	GLOSSID     *int     `json:"GLOSS ID"`
	Country     *string  `json:"Country"`
	Date        *string  `json:"Date"`
}

func GetPsmslData() ([]PsmslData, error) {
	return queryAll(TideDB, func(rows *sql.Rows, d *PsmslData) error {
		return rows.Scan(&d.StationName, &d.Id, &d.Lat, &d.Lon, &d.GLOSSID, &d.Country, &d.Date, &d.Coastline, &d.Station)
	}, `select station_name, id, lat, lon, gloss_id, country, date, coastline, station from station_info_psmsl`)
}

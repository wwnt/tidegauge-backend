package db

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"tide/internal/common"
	"tide/internal/custype"

	"github.com/google/uuid"
)

// StatusEvent represents one station-level or item-level status change stored in status_events.
type StatusEvent struct {
	Seq       int64          `json:"seq"`
	StationId uuid.UUID      `json:"station_id"`
	ItemName  string         `json:"item_name"`
	Status    common.Status  `json:"status"`
	Detail    string         `json:"detail"`
	ChangedAt custype.UnixMs `json:"changed_at"`
}

// StatusEventFilter parameterizes GET /statusEvents queries.
type StatusEventFilter struct {
	StationId       uuid.UUID
	ItemName        string
	Scope           string // "", "all", "station", "item"
	Start           custype.UnixMs
	End             custype.UnixMs
	BeforeChangedAt custype.UnixMs
	BeforeSeq       int64
	Limit           int
	IsAdmin         bool
	Username        string
}

// StatusEventPage is the cursor-paginated response returned by QueryStatusEvents.
type StatusEventPage struct {
	Items      []StatusEvent `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
}

// StatusInterval represents a continuous duration spent in Status starting at StartedAt.
// EndedAt == 0 means the status is still active (open interval).
type StatusInterval struct {
	Status    common.Status  `json:"status"`
	Detail    string         `json:"detail"`
	StartedAt custype.UnixMs `json:"started_at"`
	EndedAt   custype.UnixMs `json:"ended_at,omitempty"`
}

// QueryStatusEvents returns filtered, cursor-paginated status events ordered newest-first.
func QueryStatusEvents(f StatusEventFilter) (StatusEventPage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	var (
		conds []string
		args  []any
	)
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if f.StationId != uuid.Nil {
		conds = append(conds, "e.station_id = "+addArg(f.StationId))
	}
	switch f.Scope {
	case "station":
		conds = append(conds, "e.item_name = ''")
	case "item":
		conds = append(conds, "e.item_name != ''")
	}
	if f.ItemName != "" {
		conds = append(conds, "e.item_name = "+addArg(f.ItemName))
	}
	if f.Start > 0 {
		conds = append(conds, "e.changed_at >= "+addArg(f.Start.ToTime()))
	}
	if f.End > 0 {
		conds = append(conds, "e.changed_at <= "+addArg(f.End.ToTime()))
	}
	if f.BeforeSeq > 0 {
		pTime := addArg(f.BeforeChangedAt.ToTime())
		pSeq := addArg(f.BeforeSeq)
		conds = append(conds, fmt.Sprintf("(e.changed_at, e.seq) < (%s, %s)", pTime, pSeq))
	}
	if !f.IsAdmin {
		pUser := addArg(f.Username)
		conds = append(conds, fmt.Sprintf(`(
			(e.item_name = '' and exists (select 1 from permissions_item_data p where p.username = %s and p.station_id = e.station_id))
			or
			(e.item_name != '' and exists (select 1 from permissions_item_data p where p.username = %s and p.station_id = e.station_id and p.item_name = e.item_name))
		)`, pUser, pUser))
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	pLimit := addArg(limit + 1)

	query := `
		select e.seq, e.station_id, e.item_name, e.status, e.detail, e.changed_at
		  from status_events e` + whereClause + `
		 order by e.changed_at desc, e.seq desc
		 limit ` + pLimit

	items, err := queryAll(TideDB, func(rows *sql.Rows, ev *StatusEvent) error {
		return rows.Scan(&ev.Seq, &ev.StationId, &ev.ItemName, &ev.Status, &ev.Detail, &ev.ChangedAt)
	}, query, args...)
	if err != nil {
		return StatusEventPage{}, err
	}

	var page StatusEventPage
	if len(items) > limit {
		page.HasMore = true
		items = items[:limit]
	}
	if items == nil {
		items = []StatusEvent{}
	}
	page.Items = items
	if page.HasMore && len(items) > 0 {
		last := items[len(items)-1]
		page.NextCursor = fmt.Sprintf("%d:%d", last.ChangedAt.ToInt64(), last.Seq)
	}
	return page, nil
}

// QueryStatusIntervals pairs consecutive status transitions for one target (station or item)
// into time intervals over [start, end]. Pass itemName == "" for station online/offline intervals.
func QueryStatusIntervals(stationId uuid.UUID, itemName string, start, end custype.UnixMs) ([]StatusInterval, error) {
	var events []StatusEvent
	scan := func(rows *sql.Rows, ev *StatusEvent) error {
		return rows.Scan(&ev.Seq, &ev.StationId, &ev.ItemName, &ev.Status, &ev.Detail, &ev.ChangedAt)
	}

	// Include the active state just before start (if any) so an outage overlapping the window start is visible.
	if start > 0 {
		prior, err := queryAll(TideDB, scan, `
			select seq, station_id, item_name, status, detail, changed_at
			  from status_events
			 where station_id = $1 and item_name = $2 and changed_at <= $3
			 order by changed_at desc, seq desc
			 limit 1`, stationId, itemName, start.ToTime())
		if err != nil {
			return nil, err
		}
		events = append(events, prior...)
	}

	var (
		conds = []string{"station_id = $1", "item_name = $2"}
		args  = []any{stationId, itemName}
	)
	if start > 0 {
		args = append(args, start.ToTime())
		conds = append(conds, fmt.Sprintf("changed_at > $%d", len(args)))
	}
	if end > 0 {
		args = append(args, end.ToTime())
		conds = append(conds, fmt.Sprintf("changed_at <= $%d", len(args)))
	}
	inRange, err := queryAll(TideDB, scan, `
		select seq, station_id, item_name, status, detail, changed_at
		  from status_events
		 where `+strings.Join(conds, " and ")+`
		 order by changed_at asc, seq asc`, args...)
	if err != nil {
		return nil, err
	}
	events = append(events, inRange...)
	if len(events) == 0 {
		return []StatusInterval{}, nil
	}

	intervals := make([]StatusInterval, 0, len(events))
	for i, ev := range events {
		startedAt := ev.ChangedAt
		if start > 0 && i == 0 && startedAt < start {
			startedAt = start
		}
		var endedAt custype.UnixMs
		if i+1 < len(events) {
			endedAt = events[i+1].ChangedAt
		} else if end > 0 {
			endedAt = end
		}
		intervals = append(intervals, StatusInterval{
			Status:    ev.Status,
			Detail:    ev.Detail,
			StartedAt: startedAt,
			EndedAt:   endedAt,
		})
	}
	return intervals, nil
}

// Legacy / temporary v1 compatibility helpers below.

func UpdateStationStatus(id uuid.UUID, status common.Status, changedAt time.Time) (int64, error) {
	res, err := Ingest(nil, []IngestStatusEvent{{
		StationID: id,
		ItemName:  "",
		ChangedAt: changedAt,
		Status:    status,
	}}, nil, nil)
	if err != nil {
		return 0, err
	}
	return int64(len(res.StatusEvents)), nil
}

func UpdateItemStatus(stationId uuid.UUID, itemName string, status common.Status, changeAt time.Time) (int64, error) {
	res, err := TideDB.Exec(
		`update items set status=$3, status_changed_at=$4 where station_id=$1 and name=$2 and (status!=$3 or status_changed_at!=$4)`,
		stationId, itemName, status, changeAt,
	)
	return checkResult(res, err)
}

func GetLatestStatusLogRowId(_ uuid.UUID) (int64, error) {
	return 0, nil
}

func SaveItemStatusLog(stationId uuid.UUID, _ int64, itemName string, status string, changedAt time.Time) (int64, error) {
	res, err := Ingest(nil, []IngestStatusEvent{{
		StationID: stationId,
		ItemName:  itemName,
		ChangedAt: changedAt,
		Status:    status,
	}}, nil, nil)
	if err != nil {
		return 0, err
	}
	return int64(len(res.StatusEvents)), nil
}

func UpdateAndSaveStatusLog(stationId uuid.UUID, _ int64, itemName string, status string, changedAt time.Time) (int64, error) {
	return SaveItemStatusLog(stationId, 0, itemName, status, changedAt)
}

type pagedItemStatusLogStruct struct {
	Total int                                `json:"total"`
	Data  []common.StationIdItemStatusStruct `json:"data"`
}

// PagedItemStatusLogs serves the compatibility GET /itemStatusLogs endpoint from status_events.
func PagedItemStatusLogs(pageNum, pageSize uint) (any, error) {
	var ds pagedItemStatusLogStruct
	err := TideDB.QueryRow(`select count(*) from status_events where item_name != ''`).Scan(&ds.Total)
	if err != nil {
		return nil, err
	}
	ds.Data, err = queryAll(TideDB, func(rows *sql.Rows, d *common.StationIdItemStatusStruct) error {
		return rows.Scan(&d.StationId, &d.ItemName, &d.Status, &d.ChangedAt)
	}, `select station_id, item_name, status, changed_at
		  from status_events
		 where item_name != ''
		 order by changed_at desc, seq desc
		 limit $1 offset $2`, pageSize, (pageNum-1)*pageSize)
	if err != nil {
		return nil, err
	}
	return ds, nil
}

func GetItemStatusLogs(stationId uuid.UUID, after int64) ([]common.RowIdItemStatusStruct, error) {
	return queryAll(TideDB, func(rows *sql.Rows, h *common.RowIdItemStatusStruct) error {
		return rows.Scan(&h.RowId, &h.ItemName, &h.Status, &h.ChangedAt)
	}, `select seq, item_name, status, changed_at
		  from status_events
		 where station_id=$1 and item_name != '' and seq > $2
		 order by seq`, stationId, after)
}

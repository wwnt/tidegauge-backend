package db

import (
	"time"

	"tide/internal/common"
	"tide/internal/custype"
)

func (s *dbSuite) TestGetItemStatusLogs() {
	got, err := GetItemStatusLogs(station1.Id, 0)
	s.Require().NoError(err)
	s.Equal(station1StatusLogs, got)
}

func (s *dbSuite) TestSaveItemStatusLog() {
	got, err := SaveItemStatusLog(station1.Id, 0, item1.Name, common.Normal, time.Now())
	s.Require().NoError(err)
	s.EqualValues(1, got)
}

func (s *dbSuite) TestUpdateAndSaveStatusLog() {
	got, err := UpdateAndSaveStatusLog(station1.Id, 0, item1.Name, common.Normal, time.Now())
	s.Require().NoError(err)
	s.EqualValues(1, got)
}

func (s *dbSuite) TestUpdateItemStatus() {
	got, err := UpdateItemStatus(station1.Id, item1.Name, common.NoStatus, time.Now())
	s.Require().NoError(err)
	s.EqualValues(1, got)
}

func (s *dbSuite) TestUpdateStationStatus() {
	got, err := UpdateStationStatus(station1.Id, common.Normal, time.Now())
	s.Require().NoError(err)
	s.EqualValues(1, got)
}

func (s *dbSuite) TestQueryStatusEventsAndIntervals() {
	// Add a station disconnect event alongside item status events.
	_, err := Ingest(nil, []IngestStatusEvent{
		{StationID: station1.Id, ItemName: "", ChangedAt: time.UnixMilli(900), Status: common.Normal},
		{StationID: station1.Id, ItemName: "", ChangedAt: time.UnixMilli(1200), Status: common.Disconnected, Detail: "eof"},
		{StationID: station1.Id, ItemName: item1.Name, ChangedAt: time.UnixMilli(1300), Status: common.Normal},
	}, nil, nil)
	s.Require().NoError(err)

	page, err := QueryStatusEvents(StatusEventFilter{
		StationId: station1.Id,
		Scope:     "station",
		Limit:     10,
		IsAdmin:   true,
	})
	s.Require().NoError(err)
	s.Len(page.Items, 2)
	s.Equal(common.Disconnected, page.Items[0].Status)
	s.Equal("eof", page.Items[0].Detail)
	s.Equal(common.Normal, page.Items[1].Status)

	// Cursor pagination across all item1 events (1000 Normal, 1100 Abnormal, 1300 Normal).
	p1, err := QueryStatusEvents(StatusEventFilter{
		StationId: station1.Id,
		ItemName:  item1.Name,
		Limit:     2,
		IsAdmin:   true,
	})
	s.Require().NoError(err)
	s.True(p1.HasMore)
	s.Len(p1.Items, 2)
	s.Equal(custype.UnixMs(1300), p1.Items[0].ChangedAt)
	s.Equal(custype.UnixMs(1100), p1.Items[1].ChangedAt)

	p2, err := QueryStatusEvents(StatusEventFilter{
		StationId:       station1.Id,
		ItemName:        item1.Name,
		BeforeChangedAt: p1.Items[1].ChangedAt,
		BeforeSeq:       p1.Items[1].Seq,
		Limit:           2,
		IsAdmin:         true,
	})
	s.Require().NoError(err)
	s.False(p2.HasMore)
	s.Len(p2.Items, 1)
	s.Equal(custype.UnixMs(1000), p2.Items[0].ChangedAt)

	// Permission filtering drops everything when normal user has no grants.
	denied, err := QueryStatusEvents(StatusEventFilter{IsAdmin: false, Username: "no_perm_user"})
	s.Require().NoError(err)
	s.Empty(denied.Items)

	// Intervals over [1050, 1400]: seed Normal @ 1000 is clamped to 1050, Abnormal @ 1100, Normal @ 1300..1400.
	intervals, err := QueryStatusIntervals(station1.Id, item1.Name, 1050, 1400)
	s.Require().NoError(err)
	s.Equal([]StatusInterval{
		{Status: common.Normal, StartedAt: 1050, EndedAt: 1100},
		{Status: common.Abnormal, StartedAt: 1100, EndedAt: 1300},
		{Status: common.Normal, StartedAt: 1300, EndedAt: 1400},
	}, intervals)
}

func (s *dbSuite) TestQueryStatusEventsSubMillisecondCursorPagination() {
	// Insert 4 legacy sub-millisecond events within the same millisecond (10000ms + 100..400µs).
	base := time.UnixMilli(10000).UTC()
	details := []string{"e1", "e2", "e3", "e4"}
	for i, d := range details {
		_, err := TideDB.Exec(
			`insert into status_events(station_id, item_name, changed_at, status, detail) values ($1, '', $2, $3, $4)`,
			station1.Id,
			base.Add(time.Duration(i+1)*100*time.Microsecond),
			common.Normal,
			d,
		)
		s.Require().NoError(err)
	}

	var (
		got             []string
		beforeChangedAt custype.UnixMs
		beforeSeq       int64
	)
	for {
		page, err := QueryStatusEvents(StatusEventFilter{
			StationId:       station1.Id,
			Scope:           "station",
			BeforeChangedAt: beforeChangedAt,
			BeforeSeq:       beforeSeq,
			Limit:           1,
			IsAdmin:         true,
		})
		s.Require().NoError(err)
		for _, ev := range page.Items {
			got = append(got, ev.Detail)
		}
		if !page.HasMore {
			break
		}
		last := page.Items[len(page.Items)-1]
		beforeChangedAt = last.ChangedAt
		beforeSeq = last.Seq
	}
	s.Equal([]string{"e4", "e3", "e2", "e1"}, got, "ms cursor pagination must not skip sub-millisecond legacy events")
}

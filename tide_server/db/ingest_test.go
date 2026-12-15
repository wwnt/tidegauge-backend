package db

import (
	"sync"
	"sync/atomic"
	"time"

	"tide/internal/common"

	"github.com/google/uuid"
)

func (s *dbSuite) TestIngestIdempotencyAndMonotonicStatus() {
	startDataSeq, startStatusSeq, err := LatestFeedSeqs()
	s.Require().NoError(err)

	clientLogID := uuid.New()
	res, err := Ingest(
		[]IngestPoint{
			{StationID: station1.Id, ItemName: item1.Name, RecordedAt: time.UnixMilli(5000), Value: 9.5},
			// Duplicate timestamp within same batch is deduplicated cleanly.
			{StationID: station1.Id, ItemName: item1.Name, RecordedAt: time.UnixMilli(5000), Value: 9.5},
			// Historical/unconfigured item auto-creates soft-deleted items row.
			{StationID: station1.Id, ItemName: "historical_item", RecordedAt: time.UnixMilli(5001), Value: 3.1},
		},
		[]IngestStatusEvent{
			{StationID: station1.Id, ItemName: item1.Name, ChangedAt: time.UnixMilli(2000), Status: common.Normal, Detail: ""},
			// Out-of-order older status event inserts history row, must NOT overwrite items.status (already at 2000).
			{StationID: station1.Id, ItemName: item1.Name, ChangedAt: time.UnixMilli(1500), Status: common.Abnormal, Detail: "timeout"},
		},
		&StationCursorUpdate{StationID: station1.Id, ClientLogID: clientLogID, AckedDataSeq: 42, AckedStatusSeq: 5},
		nil,
	)
	s.Require().NoError(err)
	s.Len(res.DataPoints, 2)
	s.Len(res.StatusEvents, 2)
	s.Len(res.AppliedStatuses, 1)
	s.Equal(common.Normal, res.AppliedStatuses[0].Status)
	s.EqualValues(2000, res.AppliedStatuses[0].ChangedAt.UnixMilli())
	s.Greater(res.AppliedStatuses[0].Seq, int64(0))

	gotItem, err := GetItemByID(item1.Id)
	s.Require().NoError(err)
	s.Equal(common.Normal, gotItem.Status)
	s.EqualValues(2000, gotItem.StatusChangedAt)

	// Subsequent backfill of an older status event persists into status_events history
	// without advancing items.status or emitting a stale AppliedStatuses entry.
	staleRes, err := Ingest(nil, []IngestStatusEvent{
		{StationID: station1.Id, ItemName: item1.Name, ChangedAt: time.UnixMilli(1800), Status: common.Abnormal, Detail: "backfill"},
	}, nil, nil)
	s.Require().NoError(err)
	s.Len(staleRes.StatusEvents, 1)
	s.Empty(staleRes.AppliedStatuses)

	gotItem, err = GetItemByID(item1.Id)
	s.Require().NoError(err)
	s.Equal(common.Normal, gotItem.Status)
	s.EqualValues(2000, gotItem.StatusChangedAt)

	// Verify QueryRelayFeed reports DataHasMore and StatusHasMore independently.
	// This test inserted 2 data points and 3 status events after start*Seq; with limit=2,
	// dataHasMore=false and statusHasMore=true.
	_, _, dataHasMore, _, _, statusHasMore, err := QueryRelayFeed("tgm-admin", true, startDataSeq, startStatusSeq, 2, 0)
	s.Require().NoError(err)
	s.False(dataHasMore)
	s.True(statusHasMore)

	storedLogID, dSeq, sSeq, err := GetStationCursor(station1.Id)
	s.Require().NoError(err)
	s.Equal(clientLogID, storedLogID)
	s.EqualValues(42, dSeq)
	s.EqualValues(5, sSeq)

	// historical_item stays soft-deleted (invisible to GetItems) while its data is stored.
	active, err := GetItems(station1.Id)
	s.Require().NoError(err)
	s.Len(active, 1)
	his, err := GetDataHistory(station1.Id, "historical_item", 0, 10000)
	s.Require().NoError(err)
	s.Len(his, 1)
}

// Verifies that pg_advisory_xact_lock prevents concurrent Ingest calls + concurrent QueryRelayFeed
// cursor polling from skipping out-of-commit-order sequence numbers.
func (s *dbSuite) TestIngestConcurrentCursorNeverSkipsRows() {
	const writers = 6
	const perWriter = 50
	const totalExpected = writers * perWriter

	var (
		wg          sync.WaitGroup
		writersDone atomic.Bool
	)
	for w := range writers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range perWriter {
				ts := time.UnixMilli(1_000_000 + int64(worker)*10000 + int64(i))
				_, err := Ingest([]IngestPoint{{
					StationID:  station1.Id,
					ItemName:   item1.Name,
					RecordedAt: ts,
					Value:      float64(worker*100 + i),
				}}, nil, nil, nil)
				s.Require().NoError(err)
			}
		}(w)
	}

	_, startDataSeq := int64(0), int64(0)
	_, startStatusSeq, err := LatestFeedSeqs()
	s.Require().NoError(err)
	startDataSeq, _, err = LatestFeedSeqs()
	s.Require().NoError(err)

	observed := make(map[int64]struct{})
	dataCursor := startDataSeq
	statusCursor := startStatusSeq

	go func() {
		wg.Wait()
		writersDone.Store(true)
	}()

	for {
		cols, nextData, dataHasMore, _, nextStatus, statusHasMore, qErr := QueryRelayFeed("tgm-admin", true, dataCursor, statusCursor, 25, 0)
		s.Require().NoError(qErr)
		for _, c := range cols {
			for _, ts := range c.Timestamps {
				observed[ts] = struct{}{}
			}
		}
		dataCursor = nextData
		statusCursor = nextStatus
		if dataHasMore || statusHasMore || nextData > dataCursor {
			continue
		}
		if writersDone.Load() {
			// One final drain poll after all writers completed.
			cols, nextData, _, _, _, _, qErr = QueryRelayFeed("tgm-admin", true, dataCursor, statusCursor, 500, 0)
			s.Require().NoError(qErr)
			for _, c := range cols {
				for _, ts := range c.Timestamps {
					observed[ts] = struct{}{}
				}
			}
			_ = nextData
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	s.Len(observed, totalExpected, "concurrent relay cursor scan must observe every committed point with zero skips")
}

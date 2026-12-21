package db

import (
	"sync"
	"sync/atomic"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"

	"github.com/google/uuid"
)

func (s *dbSuite) TestIngestIdempotencyAndMonotonicStatus() {
	startDataSeq, startStatusSeq, err := LatestFeedSeqs(0)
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
	page, err := QueryRelayFeed("tgm-admin", true, startDataSeq, startStatusSeq, 2, 0)
	s.Require().NoError(err)
	s.False(page.DataHasMore)
	s.True(page.StatusHasMore)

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

	startDataSeq, startStatusSeq, err := LatestFeedSeqs(0)
	s.Require().NoError(err)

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

	observed := make(map[int64]struct{})
	dataCursor := startDataSeq
	statusCursor := startStatusSeq

	go func() {
		wg.Wait()
		writersDone.Store(true)
	}()

	for {
		page, qErr := QueryRelayFeed("tgm-admin", true, dataCursor, statusCursor, 25, 0)
		s.Require().NoError(qErr)
		for _, c := range page.Columns {
			for _, ts := range c.Timestamps {
				observed[ts] = struct{}{}
			}
		}
		prevData := dataCursor
		dataCursor = page.NextDataSeq
		statusCursor = page.NextStatusSeq
		if page.DataHasMore || page.StatusHasMore || page.NextDataSeq > prevData {
			continue
		}
		if writersDone.Load() {
			// One final drain poll after all writers completed.
			page, qErr = QueryRelayFeed("tgm-admin", true, dataCursor, statusCursor, 500, 0)
			s.Require().NoError(qErr)
			for _, c := range page.Columns {
				for _, ts := range c.Timestamps {
					observed[ts] = struct{}{}
				}
			}
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	s.Len(observed, totalExpected, "concurrent relay cursor scan must observe every committed point with zero skips")
}

func (s *dbSuite) TestLatestFeedSeqsAndQueryRelayBackfill() {
	// Ensure sync_state exists.
	syncState, err := EnsureSyncState()
	s.Require().NoError(err)

	// Use a dedicated item so pre-seeded fixture rows on item1 don't mix into pagination assertions.
	const bfItem = "bf_cond"
	s.Require().NoError(EditItem(Item{StationId: station1.Id, Name: bfItem, Type: "conductivity", DeviceName: device1.Name}))

	now := time.Now().UTC().Truncate(time.Millisecond)
	old1 := time.UnixMicro(1_700_000_000_100_100).UTC() // sub-millisecond .100ms
	old2 := time.UnixMicro(1_700_000_000_100_600).UTC() // same millisecond, +.500us
	old3 := time.UnixMicro(1_700_000_001_000_000).UTC()

	_, err = Ingest(
		[]IngestPoint{
			{StationID: station1.Id, ItemName: bfItem, RecordedAt: old1, Value: 1.1},
			{StationID: station1.Id, ItemName: bfItem, RecordedAt: old2, Value: 1.2},
			{StationID: station1.Id, ItemName: bfItem, RecordedAt: old3, Value: 1.3},
			// Delayed fresh point inside 1h window.
			{StationID: station1.Id, ItemName: bfItem, RecordedAt: now, Value: 9.9},
		},
		[]IngestStatusEvent{
			{StationID: station1.Id, ItemName: "", ChangedAt: old1, Status: common.Normal, Detail: "online"},
			{StationID: station1.Id, ItemName: bfItem, ChangedAt: old1, Status: common.Abnormal, Detail: "subms-1"},
			{StationID: station1.Id, ItemName: bfItem, ChangedAt: old2, Status: common.Normal, Detail: "subms-2"},
		},
		nil, nil,
	)
	s.Require().NoError(err)

	// LatestFeedSeqs with 1h delay must stop strictly before the fresh point.
	noDelaySeq, _, err := LatestFeedSeqs(0)
	s.Require().NoError(err)
	delayedSeq, _, err := LatestFeedSeqs(time.Hour)
	s.Require().NoError(err)
	s.Less(delayedSeq, noDelaySeq, "LatestFeedSeqs must not advance past delayed rows")

	// Backfill status across 2 targets with limit=1 (exercises exact boundary & sub-ms keyset cursor).
	targets := []syncwire.BackfillTarget{
		{StationID: station1.Id, ItemName: ""},
		{StationID: station1.Id, ItemName: bfItem},
	}
	var gotEvents []syncwire.StatusEvent
	rem := targets
	hasAfter := false
	afterMicro := int64(0)
	afterSeq := int64(0)
	pages := 0
	for len(rem) > 0 {
		pages++
		s.LessOrEqual(pages, 10, "backfill pagination must not loop")
		resp, qErr := QueryRelayBackfill("tgm-admin", true, syncwire.RelayBackfillRequest{
			Kind:       syncwire.BackfillKindStatus,
			Targets:    rem,
			HasAfter:   hasAfter,
			AfterMicro: afterMicro,
			AfterSeq:   afterSeq,
		}, 1, 0)
		s.Require().NoError(qErr)
		s.Equal(syncState.LogID, resp.LogID)
		gotEvents = append(gotEvents, resp.StatusEvents...)
		rem = rem[resp.CompletedCount:]
		if resp.HasMore && resp.HasNextCursor {
			hasAfter = true
			afterMicro = resp.NextAfterMicro
			afterSeq = resp.NextAfterSeq
		} else {
			hasAfter = false
			afterMicro = 0
			afterSeq = 0
		}
	}
	s.Len(gotEvents, 3)
	s.Equal("", gotEvents[0].ItemName)
	s.Equal("subms-1", gotEvents[1].Detail)
	s.Equal("subms-2", gotEvents[2].Detail)

	// Backfill data with limit=1 and 1h delay: must paginate past sub-ms rows and exclude the fresh point.
	rem = []syncwire.BackfillTarget{{StationID: station1.Id, ItemName: bfItem}}
	hasAfter = false
	afterMicro = 0
	var gotVals []float64
	pages = 0
	for len(rem) > 0 {
		pages++
		s.LessOrEqual(pages, 10, "data backfill pagination must not loop on sub-millisecond timestamps")
		resp, qErr := QueryRelayBackfill("tgm-admin", true, syncwire.RelayBackfillRequest{
			Kind:       syncwire.BackfillKindData,
			Targets:    rem,
			HasAfter:   hasAfter,
			AfterMicro: afterMicro,
		}, 1, time.Hour)
		s.Require().NoError(qErr)
		for _, col := range resp.Columns {
			gotVals = append(gotVals, col.Values...)
		}
		rem = rem[resp.CompletedCount:]
		if resp.HasMore && resp.HasNextCursor {
			hasAfter = true
			afterMicro = resp.NextAfterMicro
		} else {
			hasAfter = false
			afterMicro = 0
		}
	}
	s.Equal([]float64{1.1, 1.2, 1.3}, gotVals)

	// Non-admin without permission receives ErrBackfillForbidden.
	_, err = QueryRelayBackfill("unprivileged_user", false, syncwire.RelayBackfillRequest{
		Kind:    syncwire.BackfillKindStatus,
		Targets: targets,
	}, 100, 0)
	s.ErrorIs(err, ErrBackfillForbidden)

	// Atomic IngestBackfill scope updates preserve opposite flags.
	tStation := UpstreamScopeTarget{StationID: station1.Id, ItemName: ""}
	tItem := UpstreamScopeTarget{StationID: station1.Id, ItemName: bfItem}
	_, err = IngestBackfill(nil, nil, &UpstreamScopeUpdate{
		UpstreamID:   upstream1.Id,
		Targets:      []UpstreamScopeTarget{tStation, tItem},
		StatusSynced: true,
	})
	s.Require().NoError(err)
	scopes, err := GetUpstreamSyncScopes(upstream1.Id)
	s.Require().NoError(err)
	s.Equal(UpstreamScopeState{StatusSynced: true, DataSynced: true}, scopes[tStation])
	s.Equal(UpstreamScopeState{StatusSynced: true, DataSynced: false}, scopes[tItem])

	_, err = IngestBackfill(nil, nil, &UpstreamScopeUpdate{
		UpstreamID: upstream1.Id,
		Targets:    []UpstreamScopeTarget{tItem},
		DataSynced: true,
	})
	s.Require().NoError(err)
	scopes, err = GetUpstreamSyncScopes(upstream1.Id)
	s.Require().NoError(err)
	s.Equal(UpstreamScopeState{StatusSynced: true, DataSynced: true}, scopes[tItem])
}

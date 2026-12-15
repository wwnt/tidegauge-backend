package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tide/internal/common"
	"tide/tide_server/db"
)

func TestPublishIngestResultBroadcastsOnlyAppliedStatuses(t *testing.T) {
	truncateDB(t)

	st := db.Station{Identifier: "pub_st", Name: "Publish Station"}
	require.NoError(t, db.EditStation(&st))

	var (
		mu       sync.Mutex
		wsEvents []SendMsgStruct
		v1Events []SendMsgStruct
	)
	wsSub := hub.NewSubscriber(context.Background(), nil, func(msg any) error {
		mu.Lock()
		wsEvents = append(wsEvents, msg.(SendMsgStruct))
		mu.Unlock()
		return nil
	})
	v1Sub := hub.NewSubscriber(context.Background(), nil, func(msg any) error {
		mu.Lock()
		v1Events = append(v1Events, msg.(SendMsgStruct))
		mu.Unlock()
		return nil
	})
	hub.Subscribe(BrokerStatusEvent, wsSub, nil)
	defer hub.Unsubscribe(BrokerStatusEvent, wsSub)
	hub.Subscribe(BrokerStatus, v1Sub, nil)
	defer hub.Unsubscribe(BrokerStatus, v1Sub)

	identifiers := map[uuid.UUID]string{st.Id: st.Identifier}

	// 1. Live transition to Normal@2000 advances stations.status and broadcasts once.
	liveRes, err := db.Ingest(nil, []db.IngestStatusEvent{
		{StationID: st.Id, ItemName: "", ChangedAt: time.UnixMilli(2000), Status: common.Normal},
	}, nil, nil)
	require.NoError(t, err)
	publishIngestResult(liveRes, identifiers, ingestPublishOpts{})

	// 2. Historical backfill of older Disconnected@1000 persists to status_events
	//    but MUST NOT broadcast to BrokerStatusEvent or BrokerStatus.
	backfillRes, err := db.Ingest(nil, []db.IngestStatusEvent{
		{StationID: st.Id, ItemName: "", ChangedAt: time.UnixMilli(1000), Status: common.Disconnected, Detail: "stale"},
	}, nil, nil)
	require.NoError(t, err)
	require.Len(t, backfillRes.StatusEvents, 1)
	require.Empty(t, backfillRes.AppliedStatuses)
	publishIngestResult(backfillRes, identifiers, ingestPublishOpts{})

	// 3. Catch-up status transition (StatusBackfill=true) suppresses individual broadcasts;
	//    publishStatusCatchupDone then emits ONE Resync frame to browsers + coalesced legacy status.
	catchupRes, err := db.Ingest(nil, []db.IngestStatusEvent{
		{StationID: st.Id, ItemName: "", ChangedAt: time.UnixMilli(3000), Status: common.Disconnected, Detail: "catchup"},
	}, nil, nil)
	require.NoError(t, err)
	require.Len(t, catchupRes.AppliedStatuses, 1)
	publishIngestResult(catchupRes, identifiers, ingestPublishOpts{StatusBackfill: true})
	publishStatusCatchupDone(catchupRes.AppliedStatuses, identifiers)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(wsEvents) == 2 && len(v1Events) == 2
	}, time.Second, 10*time.Millisecond)

	// Give the async subscriber goroutines a brief moment to catch any unintended extra message.
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, wsEvents, 2)
	require.Equal(t, kMsgStatusEvent, wsEvents[0].Type)
	body, ok := wsEvents[0].Body.(StatusEventBody)
	require.True(t, ok)
	require.Equal(t, common.Normal, body.Status)
	require.EqualValues(t, 2000, body.ChangedAt)

	require.Equal(t, kMsgResync, wsEvents[1].Type)
	require.Nil(t, wsEvents[1].Body)

	require.Len(t, v1Events, 2)
	require.Equal(t, kMsgUpdateStationStatus, v1Events[0].Type)
	require.Equal(t, kMsgUpdateStationStatus, v1Events[1].Type)
}

func TestPublishIngestResultRespectsDataBackfillFlagWithoutClockHeuristic(t *testing.T) {
	truncateDB(t)

	st := db.Station{Identifier: "pub_data_st", Name: "Publish Data Station"}
	require.NoError(t, db.EditStation(&st))
	require.NoError(t, db.EditDevice(db.Device{StationId: st.Id, Name: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "water_level", Type: "water_level", DeviceName: "dev1"}))

	var (
		mu       sync.Mutex
		liveData []forwardDataStruct
		missData []forwardDataStruct
	)
	liveSub := hub.NewSubscriber(context.Background(), nil, func(msg any) error {
		mu.Lock()
		liveData = append(liveData, msg.(forwardDataStruct))
		mu.Unlock()
		return nil
	})
	missSub := hub.NewSubscriber(context.Background(), nil, func(msg any) error {
		mu.Lock()
		missData = append(missData, msg.(forwardDataStruct))
		mu.Unlock()
		return nil
	})
	topic := common.StationItemStruct{StationId: st.Id, ItemName: "water_level"}
	hub.Subscribe(BrokerData, liveSub, map[any]struct{}{topic: {}})
	defer hub.Unsubscribe(BrokerData, liveSub)
	hub.Subscribe(BrokerMissingData, missSub, map[any]struct{}{topic: {}})
	defer hub.Unsubscribe(BrokerMissingData, missSub)

	// 1. Live point from 1 hour ago (e.g. delayed relay feed) MUST still publish when DataBackfill=false.
	oldButLive := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	liveRes, err := db.Ingest([]db.IngestPoint{{
		StationID: st.Id, ItemName: "water_level", RecordedAt: oldButLive, Value: 1.25,
	}}, nil, nil, nil)
	require.NoError(t, err)
	publishIngestResult(liveRes, nil, ingestPublishOpts{DataBackfill: false})

	// 2. Fresh point explicitly marked DataBackfill=true MUST route to BrokerMissingData (when Delayed)
	//    and MUST NOT publish to live BrokerData.
	freshBackfill := time.Now().Truncate(time.Millisecond)
	bfRes, err := db.Ingest([]db.IngestPoint{{
		StationID: st.Id, ItemName: "water_level", RecordedAt: freshBackfill, Value: 2.5,
	}}, nil, nil, nil)
	require.NoError(t, err)
	publishIngestResult(bfRes, nil, ingestPublishOpts{Delayed: true, DataBackfill: true})

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(liveData) == 1 && len(missData) == 1
	}, time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, liveData, 1)
	require.Equal(t, 1.25, liveData[0].Value)
	require.Len(t, missData, 1)
	require.Equal(t, kMsgMissData, missData[0].Type)
	require.Equal(t, 2.5, missData[0].Value)
}

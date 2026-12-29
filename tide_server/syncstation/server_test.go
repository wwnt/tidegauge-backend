package syncstation_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"
	"tide/tide_server/db"
	"tide/tide_server/global"
	"tide/tide_server/syncstation"
	"tide/tide_server/test"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if os.Getenv("TIDE_RUN_INTEGRATION_TESTS") == "" {
		os.Exit(0)
	}
	global.ReadConfig("../config.test.json")
	cleanupDB, err := test.InitDB()
	if err != nil {
		panic(err)
	}
	db.Init()
	code := m.Run()
	db.CloseDB()
	cleanupDB()
	os.Exit(code)
}

func resetStationTestDB(t *testing.T) {
	t.Helper()
	_, err := db.TideDB.Exec(`
		truncate table item_data restart identity cascade;
		truncate table status_events restart identity cascade;
		truncate table sync_state restart identity cascade;
		truncate table devices restart identity cascade;
		truncate table device_record restart identity cascade;
		truncate table upstreams restart identity cascade;
		truncate table upstream_stations restart identity cascade;
		truncate table permissions_item_data restart identity cascade;
		truncate table items restart identity cascade;
		truncate table stations restart identity cascade;
		truncate table permissions_camera_status restart identity cascade;
	`)
	require.NoError(t, err)
	_, err = db.EnsureSyncState()
	require.NoError(t, err)
}

type fakeInfoSyncer struct{}

func (fakeInfoSyncer) SyncStationInfo(stationID uuid.UUID, info common.StationInfoStruct) error {
	for devName, items := range info.Devices {
		if err := db.EditDevice(db.Device{StationId: stationID, Name: devName}); err != nil {
			return err
		}
		for typ, name := range items {
			if err := db.EditItem(db.Item{StationId: stationID, Name: name, Type: typ, DeviceName: devName}); err != nil {
				return err
			}
		}
	}
	return nil
}

type fakeNotifier struct {
	mu               sync.Mutex
	points           int
	events           int
	backfillPoints   int
	livePoints       int
	liveApplied      []db.InsertedStatusEvent
	catchupDoneCalls int
	catchupApplied   []db.InsertedStatusEvent
}

func (n *fakeNotifier) OnIngest(res db.IngestResult, _ map[uuid.UUID]string, hints syncstation.IngestHints) {
	n.mu.Lock()
	n.points += len(res.DataPoints)
	n.events += len(res.StatusEvents)
	if hints.DataBackfill {
		n.backfillPoints += len(res.DataPoints)
	} else {
		n.livePoints += len(res.DataPoints)
	}
	if !hints.StatusBackfill {
		n.liveApplied = append(n.liveApplied, res.AppliedStatuses...)
	}
	n.mu.Unlock()
}

func (n *fakeNotifier) OnStatusCatchupDone(applied []db.InsertedStatusEvent, _ map[uuid.UUID]string) {
	n.mu.Lock()
	n.catchupDoneCalls++
	n.catchupApplied = append(n.catchupApplied, applied...)
	n.mu.Unlock()
}

func TestStationSessionUploadAckAndSnapshot(t *testing.T) {
	resetStationTestDB(t)

	st := db.Station{Identifier: "st_v3", Name: "Station V3", Cameras: json.RawMessage(`["cam1"]`)}
	require.NoError(t, db.EditStation(&st))

	notifier := &fakeNotifier{}
	srv := &syncstation.Server{
		InfoSyncer: fakeInfoSyncer{},
		Notifier:   notifier,
	}

	cConn, sConn := net.Pipe()
	cSess, err := yamux.Client(cConn, nil)
	require.NoError(t, err)
	defer func() { _ = cSess.Close() }()
	sSess, err := yamux.Server(sConn, nil)
	require.NoError(t, err)
	defer func() { _ = sSess.Close() }()

	// Camera snapshot handler on station side.
	go func() {
		for {
			cmdStream, aErr := cSess.Accept()
			if aErr != nil {
				return
			}
			go func() {
				defer func() { _ = cmdStream.Close() }()
				kind, payload, rErr := syncwire.ReadFrame(cmdStream, 0)
				if rErr != nil || kind != syncwire.FrameCameraReq {
					return
				}
				var req syncwire.CameraReq
				_ = syncwire.DecodeJSON(payload, &req)
				_ = syncwire.WriteFrame(cmdStream, syncwire.FrameCameraResp, syncwire.EncodeCameraResp([]byte("jpg:"+req.CameraName), ""))
			}()
		}
	}()

	srvDone := make(chan error, 1)
	go func() {
		stream, aErr := sSess.Accept()
		if aErr != nil {
			srvDone <- aErr
			return
		}
		defer func() { _ = stream.Close() }()
		srvDone <- srv.HandleSession(context.Background(), sSess, stream, "10.0.0.1:1234")
	}()

	mainStream, err := cSess.Open()
	require.NoError(t, err)

	clientLogID := uuid.NewString()
	require.NoError(t, syncwire.WriteJSONFrame(mainStream, syncwire.FrameHello, syncwire.Hello{
		Identifier:  st.Identifier,
		ClientLogID: clientLogID,
		Devices:     common.StringMapMap{"dev1": {"water_level": "water_level"}, "gpio": {"gpio_state": "door"}},
		Cameras:     []string{"cam1"},
		GPIOItems:   []string{"door"},
	}))

	kind, payload, err := syncwire.ReadFrame(mainStream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FrameHelloAck, kind)
	var ack syncwire.HelloAck
	require.NoError(t, syncwire.DecodeJSON(payload, &ack))
	require.NotEmpty(t, ack.ServerLogID)
	require.EqualValues(t, 0, ack.AckedDataSeq)

	// Push one batch and verify FramePushAck.
	batchPayload, err := syncwire.EncodeBatch(syncwire.Batch{
		DataMaxSeq:   15,
		StatusMaxSeq: 2,
		Columns: []syncwire.DataColumn{
			{ItemName: "water_level", Timestamps: []int64{1000, 2000}, Values: []float64{1.5, 1.6}},
			{ItemName: "door", Timestamps: []int64{1500}, Values: []float64{1}},
		},
		StatusEvents: []syncwire.StatusEvent{
			{ItemName: "water_level", ChangedAt: 1000, Status: common.Normal},
		},
	})
	require.NoError(t, err)
	require.NoError(t, syncwire.WriteFrame(mainStream, syncwire.FramePushBatch, batchPayload))

	kind, payload, err = syncwire.ReadFrame(mainStream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FramePushAck, kind)
	dSeq, sSeq, err := syncwire.DecodePushAck(payload)
	require.NoError(t, err)
	require.EqualValues(t, 15, dSeq)
	require.EqualValues(t, 2, sSeq)

	// Verify live camera snapshot via concurrent yamux stream.
	jpg, err := srv.RequestSnapshot(st.Id, "cam1", 3*time.Second)
	require.NoError(t, err)
	require.Equal(t, []byte("jpg:cam1"), jpg)

	// Close stream cleanly and check persisted disconnect status & data.
	_ = mainStream.Close()
	_ = cSess.Close()
	require.NoError(t, <-srvDone)

	his, err := db.GetDataHistory(st.Id, "water_level", 0, 5000)
	require.NoError(t, err)
	require.Len(t, his, 2)

	// Verify GPIO status was set to NoStatus monotonically.
	items, err := db.GetItems(st.Id)
	require.NoError(t, err)
	for _, it := range items {
		if it.Name == "door" {
			require.Equal(t, common.NoStatus, it.Status)
		}
	}

	// Verify station disconnect recorded a Disconnected event in status_events with ms precision.
	page, err := db.QueryStatusEvents(db.StatusEventFilter{
		StationId: st.Id, Scope: "station", Limit: 10, IsAdmin: true,
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(page.Items), 2)
	require.Equal(t, common.Disconnected, page.Items[0].Status)

	var subMsCount int
	err = db.TideDB.QueryRow(
		`select count(*) from status_events where station_id = $1 and item_name = '' and changed_at != date_trunc('milliseconds', changed_at)`,
		st.Id,
	).Scan(&subMsCount)
	require.NoError(t, err)
	require.Zero(t, subMsCount, "station online/offline events must be truncated to millisecond precision")
}

func TestStationSyncTokenAuthAndSessionReplacement(t *testing.T) {
	resetStationTestDB(t)

	st := db.Station{Identifier: "st_auth", Name: "Station Auth"}
	require.NoError(t, db.EditStation(&st))
	const secretToken = "super-secret-station-token"
	require.NoError(t, db.SetStationSyncToken(st.Id, secretToken))

	notifier := &fakeNotifier{}
	srv := &syncstation.Server{
		InfoSyncer: fakeInfoSyncer{},
		Notifier:   notifier,
		RemoteAddrFunc: func(r *http.Request) string {
			if ip := r.Header.Get("X-Real-IP"); ip != "" {
				return ip
			}
			return r.RemoteAddr
		},
	}

	mux := http.NewServeMux()
	mux.Handle("POST "+syncwire.StationPath, srv)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	endpoint := httpSrv.URL + syncwire.StationPath

	// 1. Missing token and wrong token must be rejected with 401 before HTTP 101 upgrade.
	for _, hdrs := range []http.Header{
		{"X-Station-Identifier": {st.Identifier}},
		{"X-Station-Identifier": {st.Identifier}, "Authorization": {"Bearer wrong-token"}},
		{"X-Station-Identifier": {"unknown_station"}, "Authorization": {"Bearer " + secretToken}},
	} {
		_, resp, err := syncwire.DoUpgrade(context.Background(), &http.Client{}, endpoint, hdrs)
		require.Error(t, err)
		require.NotNil(t, resp)
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		_ = resp.Body.Close()
	}

	dialAndHello := func(clientLogID, realIP string) (*yamux.Session, net.Conn, syncwire.HelloAck) {
		hdrs := http.Header{
			"X-Station-Identifier": {st.Identifier},
			"Authorization":        {"Bearer " + secretToken},
			"X-Real-IP":            {realIP},
		}
		conn, _, err := syncwire.DoUpgrade(context.Background(), &http.Client{}, endpoint, hdrs)
		require.NoError(t, err)
		sess, err := yamux.Client(conn, nil)
		require.NoError(t, err)
		stream, err := sess.Open()
		require.NoError(t, err)

		require.NoError(t, syncwire.WriteJSONFrame(stream, syncwire.FrameHello, syncwire.Hello{
			Identifier:  st.Identifier,
			ClientLogID: clientLogID,
			Devices:     common.StringMapMap{"dev1": {"water_level": "water_level"}},
		}))
		kind, payload, err := syncwire.ReadFrame(stream, 0)
		require.NoError(t, err)
		require.Equal(t, syncwire.FrameHelloAck, kind)
		var ack syncwire.HelloAck
		require.NoError(t, syncwire.DecodeJSON(payload, &ack))
		return sess, stream, ack
	}

	clientLogID := uuid.NewString()
	sess1, stream1, _ := dialAndHello(clientLogID, "203.0.113.10")
	defer func() { _ = stream1.Close(); _ = sess1.Close() }()

	// Verify real client IP was persisted to stations.ip_addr.
	stations, err := db.GetStations()
	require.NoError(t, err)
	require.Len(t, stations, 1)
	require.Equal(t, "203.0.113.10", stations[0].IpAddr)
	require.Equal(t, common.Normal, stations[0].Status)

	// 2. Second connection replaces active first session without recording a spurious Disconnected event.
	sess2, stream2, _ := dialAndHello(clientLogID, "203.0.113.20")
	defer func() { _ = stream2.Close(); _ = sess2.Close() }()

	select {
	case <-sess1.CloseChan():
	case <-time.After(3 * time.Second):
		t.Fatal("expected replaced first session to be closed")
	}

	// Station remains Normal with updated IP and only 1 Normal status event so far (no Disconnected flap).
	stations, err = db.GetStations()
	require.NoError(t, err)
	require.Equal(t, "203.0.113.20", stations[0].IpAddr)
	require.Equal(t, common.Normal, stations[0].Status)

	page, err := db.QueryStatusEvents(db.StatusEventFilter{
		StationId: st.Id, Scope: "station", Limit: 10, IsAdmin: true,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, common.Normal, page.Items[0].Status)

	// Push batch over replacement session and verify ack.
	payload, err := syncwire.EncodeBatch(syncwire.Batch{
		DataMaxSeq: 7,
		Columns:    []syncwire.DataColumn{{ItemName: "water_level", Timestamps: []int64{3000}, Values: []float64{2.3}}},
	})
	require.NoError(t, err)
	require.NoError(t, syncwire.WriteFrame(stream2, syncwire.FramePushBatch, payload))
	kind, ackPayload, err := syncwire.ReadFrame(stream2, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FramePushAck, kind)
	dSeq, _, err := syncwire.DecodePushAck(ackPayload)
	require.NoError(t, err)
	require.EqualValues(t, 7, dSeq)

	// 3. Closing active replacement session records a single Disconnected event.
	_ = stream2.Close()
	_ = sess2.Close()
	require.Eventually(t, func() bool {
		p, qErr := db.QueryStatusEvents(db.StatusEventFilter{
			StationId: st.Id, Scope: "station", Limit: 10, IsAdmin: true,
		})
		return qErr == nil && len(p.Items) == 2 && p.Items[0].Status == common.Disconnected
	}, 3*time.Second, 20*time.Millisecond)
}

func TestStationMultiBatchCatchupSuppressesLiveAndFlushesResync(t *testing.T) {
	resetStationTestDB(t)

	st := db.Station{Identifier: "st_catchup", Name: "Station Catchup"}
	require.NoError(t, db.EditStation(&st))

	notifier := &fakeNotifier{}
	srv := &syncstation.Server{
		InfoSyncer: fakeInfoSyncer{},
		Notifier:   notifier,
	}

	cConn, sConn := net.Pipe()
	cSess, err := yamux.Client(cConn, nil)
	require.NoError(t, err)
	defer func() { _ = cSess.Close() }()
	sSess, err := yamux.Server(sConn, nil)
	require.NoError(t, err)
	defer func() { _ = sSess.Close() }()

	srvDone := make(chan error, 1)
	go func() {
		stream, aErr := sSess.Accept()
		if aErr != nil {
			srvDone <- aErr
			return
		}
		defer func() { _ = stream.Close() }()
		srvDone <- srv.HandleSession(context.Background(), sSess, stream, "10.0.0.2:1234")
	}()

	mainStream, err := cSess.Open()
	require.NoError(t, err)

	require.NoError(t, syncwire.WriteJSONFrame(mainStream, syncwire.FrameHello, syncwire.Hello{
		Identifier:  st.Identifier,
		ClientLogID: uuid.NewString(),
		Devices:     common.StringMapMap{"dev1": {"water_level": "water_level"}},
	}))
	kind, _, err := syncwire.ReadFrame(mainStream, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FrameHelloAck, kind)

	pushBatch := func(b syncwire.Batch) {
		raw, eErr := syncwire.EncodeBatch(b)
		require.NoError(t, eErr)
		require.NoError(t, syncwire.WriteFrame(mainStream, syncwire.FramePushBatch, raw))
		k, _, rErr := syncwire.ReadFrame(mainStream, 0)
		require.NoError(t, rErr)
		require.Equal(t, syncwire.FramePushAck, k)
	}

	// Batch 1 (backfill): DataHasMore=true, StatusHasMore=true -> intermediate Abnormal@1000 suppressed.
	pushBatch(syncwire.Batch{
		DataMaxSeq:    1,
		StatusMaxSeq:  1,
		DataHasMore:   true,
		StatusHasMore: true,
		Columns:       []syncwire.DataColumn{{ItemName: "water_level", Timestamps: []int64{1000}, Values: []float64{1.0}}},
		StatusEvents:  []syncwire.StatusEvent{{ItemName: "water_level", ChangedAt: 1000, Status: common.Abnormal, Detail: "timeout"}},
	})

	// Batch 2 (finishes both backfills): DataHasMore=false, StatusHasMore=false -> OnStatusCatchupDone fires once with Normal@2000.
	pushBatch(syncwire.Batch{
		DataMaxSeq:    2,
		StatusMaxSeq:  2,
		DataHasMore:   false,
		StatusHasMore: false,
		Columns:       []syncwire.DataColumn{{ItemName: "water_level", Timestamps: []int64{2000}, Values: []float64{2.0}}},
		StatusEvents:  []syncwire.StatusEvent{{ItemName: "water_level", ChangedAt: 2000, Status: common.Normal}},
	})

	// Batch 3 (live): broadcasts live point and live status transition immediately.
	pushBatch(syncwire.Batch{
		DataMaxSeq:    3,
		StatusMaxSeq:  3,
		DataHasMore:   false,
		StatusHasMore: false,
		Columns:       []syncwire.DataColumn{{ItemName: "water_level", Timestamps: []int64{3000}, Values: []float64{3.0}}},
		StatusEvents:  []syncwire.StatusEvent{{ItemName: "water_level", ChangedAt: 3000, Status: common.Abnormal, Detail: "live"}},
	})

	_ = mainStream.Close()
	_ = cSess.Close()
	require.NoError(t, <-srvDone)

	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	require.Equal(t, 2, notifier.backfillPoints)
	require.Equal(t, 1, notifier.livePoints)
	require.Equal(t, 1, notifier.catchupDoneCalls)
	require.Len(t, notifier.catchupApplied, 1)
	require.Equal(t, common.Normal, notifier.catchupApplied[0].Status)
	require.EqualValues(t, 2000, notifier.catchupApplied[0].ChangedAt.UnixMilli())

	// Live item transitions: only the live Batch 3 Abnormal@3000 (not Batch 1/2 backfill).
	var itemLive []db.InsertedStatusEvent
	for _, ev := range notifier.liveApplied {
		if ev.ItemName == "water_level" {
			itemLive = append(itemLive, ev)
		}
	}
	require.Len(t, itemLive, 1)
	require.Equal(t, common.Abnormal, itemLive[0].Status)
	require.EqualValues(t, 3000, itemLive[0].ChangedAt.UnixMilli())
}

type chainedReplacementSyncer struct {
	mu       sync.Mutex
	calls    int
	bEntered chan struct{}
	bRelease chan struct{}
}

func (s *chainedReplacementSyncer) SyncStationInfo(stationID uuid.UUID, info common.StationInfoStruct) error {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()

	switch call {
	case 1:
		return fakeInfoSyncer{}.SyncStationInfo(stationID, info)
	case 2:
		close(s.bEntered)
		<-s.bRelease
		return fakeInfoSyncer{}.SyncStationInfo(stationID, info)
	default:
		return errors.New("simulated info sync failure on C")
	}
}

// Verifies chained A -> B -> C replacement where B replaces A, C replaces B before B completes
// its handshake, and C fails before HelloAck: ownership of online/Normal state must propagate
// through B to C so the station still transitions cleanly to Disconnected rather than sticking Normal.
func TestStationChainedReplacementPreservesDisconnectOwnership(t *testing.T) {
	resetStationTestDB(t)

	st := db.Station{Identifier: "st_chain", Name: "Station Chain"}
	require.NoError(t, db.EditStation(&st))

	syncer := &chainedReplacementSyncer{
		bEntered: make(chan struct{}),
		bRelease: make(chan struct{}),
	}
	srv := &syncstation.Server{
		InfoSyncer: syncer,
		Notifier:   &fakeNotifier{},
	}

	mux := http.NewServeMux()
	mux.Handle("POST "+syncwire.StationPath, srv)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()
	endpoint := httpSrv.URL + syncwire.StationPath

	openAndSendHello := func() (*yamux.Session, net.Conn) {
		conn, _, err := syncwire.DoUpgrade(context.Background(), &http.Client{}, endpoint, http.Header{
			"X-Station-Identifier": {st.Identifier},
		})
		require.NoError(t, err)
		sess, err := yamux.Client(conn, nil)
		require.NoError(t, err)
		stream, err := sess.Open()
		require.NoError(t, err)
		require.NoError(t, syncwire.WriteJSONFrame(stream, syncwire.FrameHello, syncwire.Hello{
			Identifier:  st.Identifier,
			ClientLogID: uuid.NewString(),
			Devices:     common.StringMapMap{"dev1": {"water_level": "water_level"}},
		}))
		return sess, stream
	}

	// 1. Session A connects and marks station Normal.
	sessA, streamA := openAndSendHello()
	defer func() { _ = streamA.Close(); _ = sessA.Close() }()
	kind, _, err := syncwire.ReadFrame(streamA, 0)
	require.NoError(t, err)
	require.Equal(t, syncwire.FrameHelloAck, kind)

	// 2. Session B replaces A, then blocks inside SyncStationInfo before completing handshake.
	sessB, streamB := openAndSendHello()
	defer func() { _ = streamB.Close(); _ = sessB.Close() }()
	select {
	case <-syncer.bEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("session B did not enter SyncStationInfo")
	}

	// 3. Session C arrives while B is still blocked inside SyncStationInfo (before HelloAck).
	// Wait until C closes B's yamux session (proving C evicted B before B ever reached
	// HelloAck/end-of-handshake), then unblock B so B exits and hands off to C.
	sessC, streamC := openAndSendHello()
	defer func() { _ = streamC.Close(); _ = sessC.Close() }()
	select {
	case <-sessB.CloseChan():
	case <-time.After(3 * time.Second):
		t.Fatal("session C did not evict session B while B was mid-handshake")
	}
	close(syncer.bRelease)

	// C's handshake failure must write Disconnected because it inherited Normal ownership through B.
	require.Eventually(t, func() bool {
		stations, qErr := db.GetStations()
		if qErr != nil || len(stations) != 1 {
			return false
		}
		return stations[0].Status == common.Disconnected
	}, 3*time.Second, 20*time.Millisecond, "station stuck in Normal after chained A->B->C replacement")

	page, err := db.QueryStatusEvents(db.StatusEventFilter{
		StationId: st.Id, Scope: "station", Limit: 10, IsAdmin: true,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	require.Equal(t, common.Disconnected, page.Items[0].Status)
	require.Equal(t, common.Normal, page.Items[1].Status)
}

package relay_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"
	"tide/internal/upstreamauth"
	"tide/tide_server/auth"
	"tide/tide_server/auth/permission"
	"tide/tide_server/db"
	"tide/tide_server/global"
	"tide/tide_server/relay"
	"tide/tide_server/test"

	"github.com/google/uuid"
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

func resetRelayTestDB(t *testing.T) {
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

func TestRelayConfigAndFeedEndToEnd(t *testing.T) {
	resetRelayTestDB(t)

	st := db.Station{Identifier: "relay_st1", Name: "Relay St 1", Cameras: json.RawMessage(`["cam1"]`)}
	require.NoError(t, db.EditStation(&st))
	require.NoError(t, db.EditDevice(db.Device{StationId: st.Id, Name: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "water_level", Type: "water_level", DeviceName: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "secret_item", Type: "air_temp", DeviceName: "dev1"}))

	permStore := permission.NewPostgres(db.TideDB)
	const relayUser = "relay_user1"
	_, err := db.TideDB.Exec(`delete from users where username=$1`, relayUser)
	require.NoError(t, err)
	_, err = db.TideDB.Exec(`insert into users(username, role) values ($1, $2)`, relayUser, auth.NormalUser)
	require.NoError(t, err)
	require.NoError(t, permStore.EditPermission(relayUser, map[uuid.UUID][]string{
		st.Id: {"water_level"},
	}))

	_, err = db.Ingest(
		[]db.IngestPoint{
			{StationID: st.Id, ItemName: "water_level", RecordedAt: time.UnixMilli(10000), Value: 1.5},
			{StationID: st.Id, ItemName: "secret_item", RecordedAt: time.UnixMilli(10000), Value: 99.0},
		},
		[]db.IngestStatusEvent{
			{StationID: st.Id, ItemName: "", ChangedAt: time.UnixMilli(9000), Status: common.Normal},
			{StationID: st.Id, ItemName: "water_level", ChangedAt: time.UnixMilli(10000), Status: common.Normal},
			{StationID: st.Id, ItemName: "secret_item", ChangedAt: time.UnixMilli(10000), Status: common.Abnormal},
		},
		nil, nil,
	)
	require.NoError(t, err)

	notifier := relay.NewFeedNotifier()
	srv := &relay.Server{
		Auth: relay.AuthDeps{
			Permission:          permStore,
			UsernameFromRequest: func(r *http.Request) string { return r.Header.Get("X-Test-User") },
			RoleFromRequest:     func(r *http.Request) int { return auth.NormalUser },
		},
		Notifier: notifier,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+syncwire.RelayConfigPath, srv.ConfigHandler)
	mux.HandleFunc("GET "+syncwire.RelayFeedPath, srv.FeedHandler)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	// 1. /relay/config respects permissions.
	req, err := http.NewRequest(http.MethodGet, httpSrv.URL+syncwire.RelayConfigPath, nil)
	require.NoError(t, err)
	req.Header.Set("X-Test-User", relayUser)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var snap relay.ConfigSnapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&snap))
	require.Len(t, snap.Stations, 1)
	require.Len(t, snap.Stations[0].Items, 1)
	require.Equal(t, "water_level", snap.Stations[0].Items[0].Name)
	require.Equal(t, []string{"water_level"}, snap.Available[st.Id])

	// 2. /relay/feed filters unauthorized items and status events cleanly.
	req2, err := http.NewRequest(http.MethodGet, httpSrv.URL+syncwire.RelayFeedPath+"?data_after=0&status_after=0&wait=0", nil)
	require.NoError(t, err)
	req2.Header.Set("X-Test-User", relayUser)
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	defer func() { _ = resp2.Body.Close() }()
	require.Equal(t, http.StatusOK, resp2.StatusCode)

	raw, err := io.ReadAll(resp2.Body)
	require.NoError(t, err)
	feed, err := syncwire.DecodeRelayFeed(raw)
	require.NoError(t, err)
	require.Len(t, feed.Columns, 1)
	require.Equal(t, "water_level", feed.Columns[0].ItemName)
	require.Equal(t, []float64{1.5}, feed.Columns[0].Values)
	require.Len(t, feed.StatusEvents, 2)

	// 3. Long-poll wakes up on Notify() when new point commits.
	req3, err := http.NewRequest(
		http.MethodGet,
		httpSrv.URL+syncwire.RelayFeedPath+"?data_after="+strconv.FormatInt(feed.NextDataSeq, 10)+"&status_after="+strconv.FormatInt(feed.NextStatusSeq, 10)+"&wait=5",
		nil,
	)
	require.NoError(t, err)
	req3.Header.Set("X-Test-User", relayUser)

	errCh := make(chan error, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		_, ingErr := db.Ingest([]db.IngestPoint{{
			StationID:  st.Id,
			ItemName:   "water_level",
			RecordedAt: time.UnixMilli(20000),
			Value:      2.25,
		}}, nil, nil, nil)
		notifier.Notify()
		errCh <- ingErr
	}()
	resp3, err := http.DefaultClient.Do(req3)
	require.NoError(t, err)
	defer func() { _ = resp3.Body.Close() }()
	require.NoError(t, <-errCh)
	require.Equal(t, http.StatusOK, resp3.StatusCode)

	raw3, err := io.ReadAll(resp3.Body)
	require.NoError(t, err)
	feed3, err := syncwire.DecodeRelayFeed(raw3)
	require.NoError(t, err)
	require.Len(t, feed3.Columns, 1)
	require.Equal(t, []float64{2.25}, feed3.Columns[0].Values)

	// 4. DataDelaySec holds back fresh points until eligible without skipping sequence numbers.
	delayedSrv := &relay.Server{
		Auth:         srv.Auth,
		Notifier:     notifier,
		DataDelaySec: func() time.Duration { return time.Hour },
	}
	muxDelayed := http.NewServeMux()
	muxDelayed.HandleFunc("GET "+syncwire.RelayFeedPath, delayedSrv.FeedHandler)
	delayedHTTP := httptest.NewServer(muxDelayed)
	defer delayedHTTP.Close()

	_, err = db.Ingest([]db.IngestPoint{{
		StationID:  st.Id,
		ItemName:   "water_level",
		RecordedAt: time.Now().Truncate(time.Millisecond),
		Value:      3.5,
	}}, nil, nil, nil)
	require.NoError(t, err)

	req4, err := http.NewRequest(
		http.MethodGet,
		delayedHTTP.URL+syncwire.RelayFeedPath+"?data_after="+strconv.FormatInt(feed3.NextDataSeq, 10)+"&status_after="+strconv.FormatInt(feed3.NextStatusSeq, 10)+"&wait=0",
		nil,
	)
	require.NoError(t, err)
	req4.Header.Set("X-Test-User", relayUser)
	resp4, err := http.DefaultClient.Do(req4)
	require.NoError(t, err)
	defer func() { _ = resp4.Body.Close() }()
	raw4, err := io.ReadAll(resp4.Body)
	require.NoError(t, err)
	feed4, err := syncwire.DecodeRelayFeed(raw4)
	require.NoError(t, err)
	require.Empty(t, feed4.Columns)
	require.Equal(t, feed3.NextDataSeq, feed4.NextDataSeq, "cursor must not advance past delayed point")
}

type fakeDownstreamNotifier struct {
	mu                sync.Mutex
	availCalls        int
	ingestCount       int
	liveApplied       []db.InsertedStatusEvent
	liveDataCount     int
	backfillDataCount int
	catchupDoneCalls  int
	catchupApplied    []db.InsertedStatusEvent
}

func (n *fakeDownstreamNotifier) OnConfigChanged(_ common.UUIDStringsMap) {
	n.mu.Lock()
	n.availCalls++
	n.mu.Unlock()
}

func (n *fakeDownstreamNotifier) OnIngest(res db.IngestResult, _ map[uuid.UUID]string, hints relay.IngestHints) {
	n.mu.Lock()
	n.ingestCount += len(res.DataPoints) + len(res.StatusEvents)
	if hints.DataBackfill {
		n.backfillDataCount += len(res.DataPoints)
	} else {
		n.liveDataCount += len(res.DataPoints)
	}
	if !hints.StatusBackfill {
		n.liveApplied = append(n.liveApplied, res.AppliedStatuses...)
	}
	n.mu.Unlock()
}

func (n *fakeDownstreamNotifier) OnStatusCatchupDone(applied []db.InsertedStatusEvent, _ map[uuid.UUID]string) {
	n.mu.Lock()
	n.catchupDoneCalls++
	n.catchupApplied = append(n.catchupApplied, applied...)
	n.mu.Unlock()
}

// Simulates an upstream server serving config/feed over HTTP and verifies RunDownstreamSync
// applies stations/items/data/status cleanly into downstream Postgres and returns ErrRelayUnsupported on 404.
func TestRelayDownstreamSyncAnd404Fallback(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "u", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()

	mux404 := http.NewServeMux()
	mux404.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	srv404 := httptest.NewServer(mux404)
	defer srv404.Close()

	auth404, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srv404.URL, Username: "u", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)
	err = relay.RunDownstreamSync(context.Background(), relay.DownstreamConfig{
		UpstreamID: up.Id,
		BaseURL:    srv404.URL,
		AuthClient: auth404,
	})
	require.ErrorIs(t, err, relay.ErrRelayUnsupported)

	// Now test full sync against mock upstream endpoints.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	editLock := &sync.Mutex{}
	notifier := &fakeDownstreamNotifier{}

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   1,
			LatestDataSeq:   10,
			LatestStatusSeq: 1,
			Stations: []relay.ConfigStation{{
				Id:         stID,
				Identifier: "up_st",
				Name:       "Upstream St",
				Cameras:    json.RawMessage(`["cam"]`),
				Devices:    []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items:      []relay.ConfigItem{{StationId: stID, Name: "water_level", Type: "water_level", DeviceName: "d1"}},
			}},
			Available: common.UUIDStringsMap{stID: {"water_level"}},
		})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		after, _ := strconv.ParseInt(r.URL.Query().Get("data_after"), 10, 64)
		if after == 0 {
			b, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 1,
				NextDataSeq:   10,
				NextStatusSeq: 1,
				Columns: []syncwire.DataColumn{{
					StationID:  stID,
					ItemName:   "water_level",
					Timestamps: []int64{2000, 3000},
					Values:     []float64{1.1, 1.2},
				}},
				StatusEvents: []syncwire.StatusEvent{{
					StationID: stID,
					ItemName:  "water_level",
					ChangedAt: 2000,
					Status:    common.Normal,
				}},
			})
			require.NoError(t, err)
			_, _ = w.Write(b)
			return
		}
		// Cancel downstream after verifying second poll sends updated data_after=10.
		require.Equal(t, int64(10), after)
		cancel()
		b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
			LogID: upstreamLogID, ConfigVersion: 1, NextDataSeq: 10, NextStatusSeq: 1,
		})
		_, _ = w.Write(b)
	})

	srvUp := httptest.NewServer(muxUp)
	defer srvUp.Close()

	authUp, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srvUp.URL, Username: "u", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)
	err = relay.RunDownstreamSync(ctx, relay.DownstreamConfig{
		UpstreamID:       up.Id,
		BaseURL:          srvUp.URL,
		AuthClient:       authUp,
		EditLock:         editLock,
		Notifier:         notifier,
		BackfillFromZero: true,
		FeedWaitSec:      1,
	})
	require.ErrorIs(t, err, context.Canceled)

	his, err := db.GetDataHistory(stID, "water_level", 0, 10000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{
		{Value: 1.1, Millisecond: 2000},
		{Value: 1.2, Millisecond: 3000},
	}, his)

	storedLogID, hasLogID, dCur, sCur, err := db.GetUpstreamCursor(up.Id)
	require.NoError(t, err)
	require.True(t, hasLogID)
	require.Equal(t, upstreamLogID, storedLogID)
	require.EqualValues(t, 10, dCur)
	require.EqualValues(t, 1, sCur)
}

// Reproduces a multi-page reconnect-after-outage catch-up followed by a live event:
//   - /relay/config returns pure metadata + watermarks (LatestDataSeq=102, LatestStatusSeq=13).
//   - Feed page 1 (StatusHasMore=true, DataHasMore=true): backfills Disconnected@1000 + data point 1.
//   - Feed page 2 (StatusHasMore=false, DataHasMore=true): backfills Normal@2000 + Abnormal@2500 + data point 2.
//     Status catch-up completes on page 2 while data still has more pages -> OnStatusCatchupDone fires once
//     with coalesced final states (Normal@2000, Abnormal@2500) and ZERO live Disconnected broadcasts.
//   - Feed page 3 (StatusHasMore=false, DataHasMore=false): finishes data catch-up AND delivers a live
//     station Disconnected@3000 while DataBackfill is still true -> live status broadcasts immediately!
func TestRelayReconnectMultiPageCatchupAndLiveTransition(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "u", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()

	// Pre-seed cursor to simulate a downstream reconnecting after a prolonged outage.
	require.NoError(t, db.SetUpstreamCursor(up.Id, upstreamLogID, 100, 10))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	notifier := &fakeDownstreamNotifier{}
	editLock := &sync.Mutex{}

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   2,
			LatestDataSeq:   103,
			LatestStatusSeq: 12,
			Stations: []relay.ConfigStation{{
				Id:         stID,
				Identifier: "station1",
				Name:       "Santa Maria - 001",
				Cameras:    json.RawMessage(`[]`),
				Devices:    []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items: []relay.ConfigItem{{
					StationId:  stID,
					Name:       "water_conductivity",
					Type:       "conductivity",
					DeviceName: "d1",
				}},
			}},
			Available: common.UUIDStringsMap{stID: {"water_conductivity"}},
		})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		dataAfter, _ := strconv.ParseInt(r.URL.Query().Get("data_after"), 10, 64)
		statusAfter, _ := strconv.ParseInt(r.URL.Query().Get("status_after"), 10, 64)
		switch {
		case statusAfter == 10:
			// Page 1: both data and status still have more pages.
			b, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   101,
				NextStatusSeq: 11,
				DataHasMore:   true,
				StatusHasMore: true,
				Columns: []syncwire.DataColumn{{
					StationID:  stID,
					ItemName:   "water_conductivity",
					Timestamps: []int64{1000},
					Values:     []float64{50.1},
				}},
				StatusEvents: []syncwire.StatusEvent{
					{StationID: stID, ItemName: "", ChangedAt: 1000, Status: common.Disconnected, Detail: "isp rotate"},
					{StationID: stID, ItemName: "water_conductivity", ChangedAt: 1500, Status: common.Normal},
				},
			})
			require.NoError(t, err)
			_, _ = w.Write(b)
		case statusAfter == 11:
			// Page 2: status catch-up finishes while data catch-up still continues.
			b, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   102,
				NextStatusSeq: 12,
				DataHasMore:   true,
				StatusHasMore: false,
				Columns: []syncwire.DataColumn{{
					StationID:  stID,
					ItemName:   "water_conductivity",
					Timestamps: []int64{2000},
					Values:     []float64{50.2},
				}},
				StatusEvents: []syncwire.StatusEvent{
					{StationID: stID, ItemName: "", ChangedAt: 2000, Status: common.Normal, Detail: "reconnected"},
					{StationID: stID, ItemName: "water_conductivity", ChangedAt: 2500, Status: common.Abnormal, Detail: "out of range"},
				},
			})
			require.NoError(t, err)
			_, _ = w.Write(b)
		case dataAfter == 102:
			// Page 3: final data backfill page + a real-time status transition arriving concurrently.
			b, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   103,
				NextStatusSeq: 13,
				DataHasMore:   false,
				StatusHasMore: false,
				Columns: []syncwire.DataColumn{{
					StationID:  stID,
					ItemName:   "water_conductivity",
					Timestamps: []int64{3000},
					Values:     []float64{50.3},
				}},
				StatusEvents: []syncwire.StatusEvent{
					{StationID: stID, ItemName: "water_conductivity", ChangedAt: 3000, Status: common.Normal, Detail: "recovered"},
				},
			})
			require.NoError(t, err)
			_, _ = w.Write(b)
		case dataAfter == 103:
			// Page 4: live point after data catch-up finished.
			b, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   104,
				NextStatusSeq: 13,
				DataHasMore:   false,
				StatusHasMore: false,
				Columns: []syncwire.DataColumn{{
					StationID:  stID,
					ItemName:   "water_conductivity",
					Timestamps: []int64{4000},
					Values:     []float64{50.4},
				}},
			})
			require.NoError(t, err)
			_, _ = w.Write(b)
		default:
			require.Equal(t, int64(104), dataAfter)
			require.Equal(t, int64(13), statusAfter)
			cancel()
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 104, NextStatusSeq: 13,
			})
			_, _ = w.Write(b)
		}
	})

	srvUp := httptest.NewServer(muxUp)
	defer srvUp.Close()

	authUp, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srvUp.URL, Username: "u", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)

	err = relay.RunDownstreamSync(ctx, relay.DownstreamConfig{
		UpstreamID:  up.Id,
		BaseURL:     srvUp.URL,
		AuthClient:  authUp,
		EditLock:    editLock,
		Notifier:    notifier,
		FeedWaitSec: 1,
	})
	require.ErrorIs(t, err, context.Canceled)

	// 1. Multi-page status catch-up must NOT emit intermediate Disconnected@1000 as live;
	//    instead OnStatusCatchupDone fires once with the coalesced final states (Normal@2000, Abnormal@2500).
	require.Equal(t, 1, notifier.catchupDoneCalls)
	require.Len(t, notifier.catchupApplied, 2)
	require.Equal(t, "", notifier.catchupApplied[0].ItemName)
	require.Equal(t, common.Normal, notifier.catchupApplied[0].Status)
	require.EqualValues(t, 2000, notifier.catchupApplied[0].ChangedAt.UnixMilli())
	require.Equal(t, "water_conductivity", notifier.catchupApplied[1].ItemName)
	require.Equal(t, common.Abnormal, notifier.catchupApplied[1].Status)
	require.EqualValues(t, 2500, notifier.catchupApplied[1].ChangedAt.UnixMilli())

	// 2. Once status catch-up finished on page 2, the live status transition on page 3 broadcasts immediately
	//    even while data catch-up was still on its final page.
	require.Len(t, notifier.liveApplied, 1)
	require.Equal(t, "water_conductivity", notifier.liveApplied[0].ItemName)
	require.Equal(t, common.Normal, notifier.liveApplied[0].Status)
	require.EqualValues(t, 3000, notifier.liveApplied[0].ChangedAt.UnixMilli())

	// 3. Pages 1-3 data points were classified as backfill (3 pts); page 4 was classified as live (1 pt).
	require.Equal(t, 3, notifier.backfillDataCount)
	require.Equal(t, 1, notifier.liveDataCount)

	// 4. status_events history must contain the complete backfilled timeline in clean seq order with detail intact.
	page, err := db.QueryStatusEvents(db.StatusEventFilter{
		StationId: stID,
		Scope:     "station",
		IsAdmin:   true,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	require.Equal(t, common.Normal, page.Items[0].Status)
	require.Equal(t, "reconnected", page.Items[0].Detail)
	require.Equal(t, common.Disconnected, page.Items[1].Status)
	require.Equal(t, "isp rotate", page.Items[1].Detail)
	require.Greater(t, page.Items[0].Seq, page.Items[1].Seq, "Normal@2000 seq must follow Disconnected@1000 seq")

	// 5. Current station state in DB is Normal@2000.
	st, err := db.GetStationByID(stID)
	require.NoError(t, err)
	require.Equal(t, common.Normal, st.Status)
	require.EqualValues(t, 2000, st.StatusChangedAt)
}

// Verifies that a brand-new downstream (no stored cursor, BackfillFromZero=false) skips historical
// item_data by starting data_cursor at LatestDataSeq, while starting status_cursor at 0 so it
// reconstructs current station/item statuses and history purely from /relay/feed.
func TestRelayColdStartDecouplesDataAndStatusCursors(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "u", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	notifier := &fakeDownstreamNotifier{}
	editLock := &sync.Mutex{}

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   1,
			LatestDataSeq:   999999,
			LatestStatusSeq: 50,
			Stations: []relay.ConfigStation{{
				Id:         stID,
				Identifier: "cold_st",
				Name:       "Cold Start Station",
				Cameras:    json.RawMessage(`[]`),
				Devices:    []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items:      []relay.ConfigItem{{StationId: stID, Name: "water_level", Type: "water_level", DeviceName: "d1"}},
			}},
			Available: common.UUIDStringsMap{stID: {"water_level"}},
		})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		dataAfter, _ := strconv.ParseInt(r.URL.Query().Get("data_after"), 10, 64)
		statusAfter, _ := strconv.ParseInt(r.URL.Query().Get("status_after"), 10, 64)
		require.EqualValues(t, 999999, dataAfter, "cold start must skip historical item_data")
		if statusAfter == 0 {
			b, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 1,
				NextDataSeq:   999999,
				NextStatusSeq: 50,
				DataHasMore:   false,
				StatusHasMore: false,
				StatusEvents: []syncwire.StatusEvent{
					{StationID: stID, ItemName: "", ChangedAt: 1000, Status: common.Normal},
					{StationID: stID, ItemName: "water_level", ChangedAt: 1000, Status: common.Normal},
				},
			})
			require.NoError(t, err)
			_, _ = w.Write(b)
			return
		}
		require.EqualValues(t, 50, statusAfter)
		cancel()
		b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
			LogID: upstreamLogID, ConfigVersion: 1, NextDataSeq: 999999, NextStatusSeq: 50,
		})
		_, _ = w.Write(b)
	})

	srvUp := httptest.NewServer(muxUp)
	defer srvUp.Close()

	authUp, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srvUp.URL, Username: "u", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)

	err = relay.RunDownstreamSync(ctx, relay.DownstreamConfig{
		UpstreamID:       up.Id,
		BaseURL:          srvUp.URL,
		AuthClient:       authUp,
		EditLock:         editLock,
		Notifier:         notifier,
		BackfillFromZero: false,
		FeedWaitSec:      1,
	})
	require.ErrorIs(t, err, context.Canceled)

	// Cold-start status replay is classified as catch-up (no toast flood), emitting 1 catch-up done.
	require.Empty(t, notifier.liveApplied)
	require.Equal(t, 1, notifier.catchupDoneCalls)
	require.Len(t, notifier.catchupApplied, 2)

	st, err := db.GetStationByID(stID)
	require.NoError(t, err)
	require.Equal(t, common.Normal, st.Status)
	require.EqualValues(t, 1000, st.StatusChangedAt)
}

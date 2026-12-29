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
	"tide/internal/custype"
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
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		resp := syncwire.RelayBackfill{
			LogID:          upstreamLogID,
			CompletedCount: len(req.Targets),
		}
		switch req.Kind {
		case syncwire.BackfillKindStatus:
			resp.StatusEvents = []syncwire.StatusEvent{{
				StationID: stID,
				ItemName:  "water_level",
				ChangedAt: 2000,
				Status:    common.Normal,
			}}
		case syncwire.BackfillKindData:
			resp.Columns = []syncwire.DataColumn{{
				StationID:  stID,
				ItemName:   "water_level",
				Timestamps: []int64{2000, 3000},
				Values:     []float64{1.1, 1.2},
			}}
		}
		b, err := syncwire.EncodeRelayBackfill(resp)
		require.NoError(t, err)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		after, _ := strconv.ParseInt(r.URL.Query().Get("data_after"), 10, 64)
		require.Equal(t, int64(10), after)
		// Wait until interleaved data backfill has finished before cancelling on steady-state poll.
		if r.URL.Query().Get("wait") == "0" {
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 1, NextDataSeq: 10, NextStatusSeq: 1,
			})
			_, _ = w.Write(b)
			return
		}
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

	// Pre-seed cursor and synced scopes to simulate a previously synced downstream reconnecting
	// after a prolonged outage.
	require.NoError(t, db.SetUpstreamCursor(up.Id, upstreamLogID, 100, 10))
	require.NoError(t, db.SeedUpstreamSyncScopes(up.Id, []db.UpstreamScopeTarget{
		{StationID: stID, ItemName: ""},
		{StationID: stID, ItemName: "water_conductivity"},
	}, true, true))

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
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, syncwire.BackfillKindStatus, req.Kind, "cold start with BackfillFromZero=false must only backfill status")
		b, err := syncwire.EncodeRelayBackfill(syncwire.RelayBackfill{
			LogID:          upstreamLogID,
			CompletedCount: len(req.Targets),
			StatusEvents: []syncwire.StatusEvent{
				{StationID: stID, ItemName: "", ChangedAt: 1000, Status: common.Normal},
				{StationID: stID, ItemName: "water_level", ChangedAt: 1000, Status: common.Normal},
			},
		})
		require.NoError(t, err)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		dataAfter, _ := strconv.ParseInt(r.URL.Query().Get("data_after"), 10, 64)
		statusAfter, _ := strconv.ParseInt(r.URL.Query().Get("status_after"), 10, 64)
		require.EqualValues(t, 999999, dataAfter, "cold start must skip historical item_data")
		require.EqualValues(t, 50, statusAfter, "cold start feed resumes from latest status seq after scoped backfill")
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

// Exercises POST /relay/backfill end-to-end against real Postgres permissions, keyset pagination,
// and data_delay_sec enforcement.
func TestRelayBackfillHandlerEndToEnd(t *testing.T) {
	resetRelayTestDB(t)

	st := db.Station{Identifier: "bf_st", Name: "Backfill St", Cameras: json.RawMessage(`[]`)}
	require.NoError(t, db.EditStation(&st))
	require.NoError(t, db.EditDevice(db.Device{StationId: st.Id, Name: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "cond", Type: "conductivity", DeviceName: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "secret", Type: "air_temp", DeviceName: "dev1"}))

	permStore := permission.NewPostgres(db.TideDB)
	const relayUser = "bf_relay_user"
	_, err := db.TideDB.Exec(`delete from users where username=$1`, relayUser)
	require.NoError(t, err)
	_, err = db.TideDB.Exec(`insert into users(username, role) values ($1, $2)`, relayUser, auth.NormalUser)
	require.NoError(t, err)
	require.NoError(t, permStore.EditPermission(relayUser, map[uuid.UUID][]string{
		st.Id: {"cond"},
	}))

	fresh := time.Now().UTC().Truncate(time.Millisecond)
	_, err = db.Ingest(
		[]db.IngestPoint{
			{StationID: st.Id, ItemName: "cond", RecordedAt: time.UnixMilli(10000), Value: 40.1},
			{StationID: st.Id, ItemName: "cond", RecordedAt: time.UnixMilli(20000), Value: 40.2},
			{StationID: st.Id, ItemName: "cond", RecordedAt: fresh, Value: 99.9},
			{StationID: st.Id, ItemName: "secret", RecordedAt: time.UnixMilli(10000), Value: 1.0},
		},
		[]db.IngestStatusEvent{
			{StationID: st.Id, ItemName: "", ChangedAt: time.UnixMilli(5000), Status: common.Normal},
			{StationID: st.Id, ItemName: "cond", ChangedAt: time.UnixMilli(10000), Status: common.Abnormal, Detail: "init"},
			{StationID: st.Id, ItemName: "cond", ChangedAt: time.UnixMilli(20000), Status: common.Normal, Detail: "ok"},
		},
		nil, nil,
	)
	require.NoError(t, err)

	srv := &relay.Server{
		Auth: relay.AuthDeps{
			Permission:          permStore,
			UsernameFromRequest: func(r *http.Request) string { return r.Header.Get("X-Test-User") },
			RoleFromRequest:     func(r *http.Request) int { return auth.NormalUser },
		},
		DataDelaySec: func() time.Duration { return time.Hour },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+syncwire.RelayBackfillPath, srv.BackfillHandler)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	doBackfill := func(reqBody syncwire.RelayBackfillRequest) (*http.Response, []byte) {
		rawReq, mErr := json.Marshal(reqBody)
		require.NoError(t, mErr)
		req, rErr := http.NewRequest(http.MethodPost, httpSrv.URL+syncwire.RelayBackfillPath, io.NopCloser(jsonReader(rawReq)))
		require.NoError(t, rErr)
		req.Header.Set("X-Test-User", relayUser)
		resp, dErr := http.DefaultClient.Do(req)
		require.NoError(t, dErr)
		body, rErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, rErr)
		return resp, body
	}

	// 1. Unauthorized target is rejected with 403 Forbidden.
	resp403, _ := doBackfill(syncwire.RelayBackfillRequest{
		Kind:    syncwire.BackfillKindStatus,
		Targets: []syncwire.BackfillTarget{{StationID: st.Id, ItemName: "secret"}},
	})
	require.Equal(t, http.StatusForbidden, resp403.StatusCode)

	// 2. Permitted status targets paginate cleanly with limit=2 across station + item targets.
	targets := []syncwire.BackfillTarget{
		{StationID: st.Id, ItemName: ""},
		{StationID: st.Id, ItemName: "cond"},
	}
	resp1, raw1 := doBackfill(syncwire.RelayBackfillRequest{
		Kind:    syncwire.BackfillKindStatus,
		Targets: targets,
		Limit:   2,
	})
	require.Equal(t, http.StatusOK, resp1.StatusCode)
	bf1, err := syncwire.DecodeRelayBackfill(raw1)
	require.NoError(t, err)
	require.Equal(t, 1, bf1.CompletedCount)
	require.True(t, bf1.HasMore)
	require.True(t, bf1.HasNextCursor)
	require.Len(t, bf1.StatusEvents, 2)

	resp2, raw2 := doBackfill(syncwire.RelayBackfillRequest{
		Kind:       syncwire.BackfillKindStatus,
		Targets:    targets[bf1.CompletedCount:],
		HasAfter:   true,
		AfterMicro: bf1.NextAfterMicro,
		AfterSeq:   bf1.NextAfterSeq,
		Limit:      2,
	})
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	bf2, err := syncwire.DecodeRelayBackfill(raw2)
	require.NoError(t, err)
	require.Equal(t, 1, bf2.CompletedCount)
	require.False(t, bf2.HasMore)
	require.Len(t, bf2.StatusEvents, 1)
	require.Equal(t, common.Normal, bf2.StatusEvents[0].Status)

	// 3. Permitted data target enforces DataDelaySec cutoff (fresh point excluded).
	respData, rawData := doBackfill(syncwire.RelayBackfillRequest{
		Kind:    syncwire.BackfillKindData,
		Targets: []syncwire.BackfillTarget{{StationID: st.Id, ItemName: "cond"}},
		Limit:   10,
	})
	require.Equal(t, http.StatusOK, respData.StatusCode)
	bfData, err := syncwire.DecodeRelayBackfill(rawData)
	require.NoError(t, err)
	require.Equal(t, 1, bfData.CompletedCount)
	require.False(t, bfData.HasMore)
	require.Len(t, bfData.Columns, 1)
	require.Equal(t, []float64{40.1, 40.2}, bfData.Columns[0].Values)
}

func jsonReader(b []byte) io.Reader {
	return &byteSliceReader{b: b}
}

type byteSliceReader struct {
	b []byte
	i int
}

func (r *byteSliceReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}

// Reproduces the Figueira da Foz dynamic permission expansion bug:
//   - Downstream initially syncs station1 and advances global cursors past all of station2's history.
//   - Downstream already holds a stale historical Abnormal event for station2/water_conductivity.
//   - Upstream expands permissions (config_version 1 -> 2) to include station2/water_conductivity
//     whose real Normal transition and historical readings sit behind the global cursors.
//   - Downstream must immediately backfill station2's status_events (healing items.status,
//     stations.status, and QueryStatusIntervals to 100% Normal + emitting one Resync), and
//     interleave station2's historical item_data backfill without stalling live station1 data.
func TestRelayDynamicPermissionExpansionBackfillsStatusAndData(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "jxu", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	st1ID := uuid.New()
	st2ID := uuid.New()

	// Seed a stale legacy Abnormal status event for station2/water_conductivity (like cloned 2022 lab history).
	_, err := db.SyncStation(up.Id, db.Station{Id: st2ID, Identifier: "station2", Name: "Figueira"})
	require.NoError(t, err)
	_, err = db.Ingest(nil, []db.IngestStatusEvent{{
		StationID: st2ID,
		ItemName:  "water_conductivity",
		ChangedAt: time.UnixMilli(1000),
		Status:    common.Abnormal,
		Detail:    "stale-2022",
	}}, nil, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu             sync.Mutex
		cfgVer         int64 = 1
		st2Permitted         = false
		feedCalls            = 0
		dataPages            = 0
		liveSent             = false
		backfillCalled       = 0
	)

	notifier := &fakeDownstreamNotifier{}
	editLock := &sync.Mutex{}

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		stations := []relay.ConfigStation{{
			Id:         st1ID,
			Identifier: "station1",
			Name:       "Santa Maria",
			Cameras:    json.RawMessage(`[]`),
			Devices:    []db.Device{{StationId: st1ID, Name: "d1", Specs: json.RawMessage(`null`)}},
			Items:      []relay.ConfigItem{{StationId: st1ID, Name: "water_level", Type: "water_level", DeviceName: "d1"}},
		}}
		avail := common.UUIDStringsMap{st1ID: {"water_level"}}
		if st2Permitted {
			stations = append(stations, relay.ConfigStation{
				Id:         st2ID,
				Identifier: "station2",
				Name:       "Figueira",
				Cameras:    json.RawMessage(`[]`),
				Devices:    []db.Device{{StationId: st2ID, Name: "d2", Specs: json.RawMessage(`null`)}},
				Items:      []relay.ConfigItem{{StationId: st2ID, Name: "water_conductivity", Type: "conductivity", DeviceName: "d2"}},
			})
			avail[st2ID] = []string{"water_conductivity"}
		}
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   cfgVer,
			LatestDataSeq:   5000,
			LatestStatusSeq: 500,
			Stations:        stations,
			Available:       avail,
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		backfillCalled++
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		resp := syncwire.RelayBackfill{LogID: upstreamLogID}
		switch req.Kind {
		case syncwire.BackfillKindStatus:
			resp.CompletedCount = len(req.Targets)
			for _, tgt := range req.Targets {
				switch {
				case tgt.StationID == st1ID && tgt.ItemName == "":
					resp.StatusEvents = append(resp.StatusEvents, syncwire.StatusEvent{
						StationID: st1ID, ItemName: "", ChangedAt: 1000, Status: common.Normal,
					})
				case tgt.StationID == st1ID && tgt.ItemName == "water_level":
					resp.StatusEvents = append(resp.StatusEvents, syncwire.StatusEvent{
						StationID: st1ID, ItemName: "water_level", ChangedAt: 1000, Status: common.Normal,
					})
				case tgt.StationID == st2ID && tgt.ItemName == "":
					resp.StatusEvents = append(resp.StatusEvents, syncwire.StatusEvent{
						StationID: st2ID, ItemName: "", ChangedAt: 4000, Status: common.Normal,
					})
				case tgt.StationID == st2ID && tgt.ItemName == "water_conductivity":
					// Real status history that happened BEFORE global status_cursor=500.
					resp.StatusEvents = append(resp.StatusEvents,
						syncwire.StatusEvent{StationID: st2ID, ItemName: "water_conductivity", ChangedAt: 3000, Status: common.Abnormal, Detail: "maintenance"},
						syncwire.StatusEvent{StationID: st2ID, ItemName: "water_conductivity", ChangedAt: 5000, Status: common.Normal, Detail: "recovered"},
					)
				}
			}
		case syncwire.BackfillKindData:
			// Deliver 2 pages of historical data for station2/water_conductivity to verify interleaving.
			require.Len(t, req.Targets, 1)
			require.Equal(t, st2ID, req.Targets[0].StationID)
			require.Equal(t, "water_conductivity", req.Targets[0].ItemName)
			dataPages++
			if dataPages == 1 {
				require.False(t, req.HasAfter)
				resp.CompletedCount = 0
				resp.HasMore = true
				resp.HasNextCursor = true
				resp.NextAfterMicro = 6000 * 1000
				resp.Columns = []syncwire.DataColumn{{
					StationID:  st2ID,
					ItemName:   "water_conductivity",
					Timestamps: []int64{5000, 6000},
					Values:     []float64{41.0, 42.0},
				}}
			} else {
				require.True(t, req.HasAfter)
				require.EqualValues(t, 6000*1000, req.AfterMicro)
				resp.CompletedCount = 1
				resp.HasMore = false
				resp.Columns = []syncwire.DataColumn{{
					StationID:  st2ID,
					ItemName:   "water_conductivity",
					Timestamps: []int64{7000},
					Values:     []float64{43.0},
				}}
			}
		}
		b, encErr := syncwire.EncodeRelayBackfill(resp)
		require.NoError(t, encErr)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		feedCalls++
		switch feedCalls {
		case 1:
			// Permission expands while connected! Global cursors advance past station2's old events.
			st2Permitted = true
			cfgVer = 2
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   5001,
				NextStatusSeq: 501,
			})
			_, _ = w.Write(b)
		case 2:
			// Interleaved non-blocking live feed poll right after page 1 of station2 data backfill!
			require.Equal(t, "0", r.URL.Query().Get("wait"), "interleaved feed poll must be non-blocking during data backfill")
			liveSent = true
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   5002,
				NextStatusSeq: 501,
				Columns: []syncwire.DataColumn{{
					StationID:  st1ID,
					ItemName:   "water_level",
					Timestamps: []int64{9000},
					Values:     []float64{2.5},
				}},
			})
			_, _ = w.Write(b)
		default:
			// Wait until data backfill completes (wait returns to >0) then stop.
			if r.URL.Query().Get("wait") != "0" {
				cancel()
			}
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   5002,
				NextStatusSeq: 501,
			})
			_, _ = w.Write(b)
		}
	})

	srvUp := httptest.NewServer(muxUp)
	defer srvUp.Close()

	authUp, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srvUp.URL, Username: "jxu", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)

	err = relay.RunDownstreamSync(ctx, relay.DownstreamConfig{
		UpstreamID:        up.Id,
		BaseURL:           srvUp.URL,
		AuthClient:        authUp,
		EditLock:          editLock,
		Notifier:          notifier,
		BackfillFromZero:  false,
		BackfillDataLimit: 2,
		FeedWaitSec:       1,
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, liveSent)
	require.GreaterOrEqual(t, backfillCalled, 4)

	// 1. station2 and water_conductivity current statuses are healed to Normal (not stuck on stale-2022 Abnormal!).
	st2, err := db.GetStationByID(st2ID)
	require.NoError(t, err)
	require.Equal(t, common.Normal, st2.Status)
	require.EqualValues(t, 4000, st2.StatusChangedAt)

	items, err := db.GetItems(st2ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, common.Normal, items[0].Status)
	require.EqualValues(t, 5000, items[0].StatusChangedAt)

	// 2. QueryStatusIntervals over [6000, 10000] reports a single 100% Normal interval (NOT Abnormal!).
	intervals, err := db.QueryStatusIntervals(st2ID, "water_conductivity", custype.UnixMs(6000), custype.UnixMs(10000))
	require.NoError(t, err)
	require.Len(t, intervals, 1)
	require.Equal(t, common.Normal, intervals[0].Status)
	require.EqualValues(t, 6000, intervals[0].StartedAt)
	require.EqualValues(t, 10000, intervals[0].EndedAt)

	// 3. Historical item_data for station2 was backfilled (classified as backfill), while station1 live point stayed live.
	his, err := db.GetDataHistory(st2ID, "water_conductivity", 0, 20000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{
		{Value: 41.0, Millisecond: 5000},
		{Value: 42.0, Millisecond: 6000},
		{Value: 43.0, Millisecond: 7000},
	}, his)
	require.Equal(t, 3, notifier.backfillDataCount)
	require.Equal(t, 1, notifier.liveDataCount)
	require.Equal(t, 2, notifier.catchupDoneCalls) // 1 for cold-start st1, 1 for newly granted st2

	// 4. upstream_sync_scopes ledger records all 4 targets as completely synced.
	scopes, err := db.GetUpstreamSyncScopes(up.Id)
	require.NoError(t, err)
	require.Equal(t, map[db.UpstreamScopeTarget]db.UpstreamScopeState{
		{StationID: st1ID, ItemName: ""}:                   {StatusSynced: true, DataSynced: true},
		{StationID: st1ID, ItemName: "water_level"}:        {StatusSynced: true, DataSynced: true},
		{StationID: st2ID, ItemName: ""}:                   {StatusSynced: true, DataSynced: true},
		{StationID: st2ID, ItemName: "water_conductivity"}: {StatusSynced: true, DataSynced: true},
	}, scopes)
}

// Verifies that revoking an item removes it from upstream_sync_scopes so a later re-grant
// automatically re-backfills any status_events and item_data missed while revoked.
func TestRelayPermissionRevokeAndRegrantRebackfills(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "jxu", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()

	// Start with itemA + itemB already synced at seq 100/20.
	require.NoError(t, db.SetUpstreamCursor(up.Id, upstreamLogID, 100, 20))
	require.NoError(t, db.SeedUpstreamSyncScopes(up.Id, []db.UpstreamScopeTarget{
		{StationID: stID, ItemName: ""},
		{StationID: stID, ItemName: "itemA"},
		{StationID: stID, ItemName: "itemB"},
	}, true, true))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu          sync.Mutex
		cfgVer      int64 = 1
		hasItemA          = true
		feedCalls         = 0
		rebackfills       = 0
	)

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		items := []relay.ConfigItem{{StationId: stID, Name: "itemB", Type: "t", DeviceName: "d1"}}
		avail := []string{"itemB"}
		if hasItemA {
			items = append(items, relay.ConfigItem{StationId: stID, Name: "itemA", Type: "t", DeviceName: "d1"})
			avail = append(avail, "itemA")
		}
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   cfgVer,
			LatestDataSeq:   100,
			LatestStatusSeq: 20,
			Stations: []relay.ConfigStation{{
				Id:         stID,
				Identifier: "st",
				Name:       "St",
				Cameras:    json.RawMessage(`[]`),
				Devices:    []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items:      items,
			}},
			Available: common.UUIDStringsMap{stID: avail},
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		rebackfills++
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, []syncwire.BackfillTarget{{StationID: stID, ItemName: "itemA"}}, req.Targets)

		resp := syncwire.RelayBackfill{LogID: upstreamLogID, CompletedCount: 1}
		if req.Kind == syncwire.BackfillKindStatus {
			resp.StatusEvents = []syncwire.StatusEvent{{
				StationID: stID, ItemName: "itemA", ChangedAt: 8000, Status: common.Normal, Detail: "regranted",
			}}
		} else {
			resp.Columns = []syncwire.DataColumn{{
				StationID: stID, ItemName: "itemA", Timestamps: []int64{8000}, Values: []float64{7.7},
			}}
		}
		b, err := syncwire.EncodeRelayBackfill(resp)
		require.NoError(t, err)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		feedCalls++
		switch feedCalls {
		case 1:
			// Step 1: revoke itemA while cursors advance.
			hasItemA = false
			cfgVer = 2
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 120, NextStatusSeq: 25,
			})
			_, _ = w.Write(b)
		case 2:
			// Step 2: verify itemA was removed from upstream_sync_scopes, then re-grant itemA!
			scopes, sErr := db.GetUpstreamSyncScopes(up.Id)
			require.NoError(t, sErr)
			_, stillPresent := scopes[db.UpstreamScopeTarget{StationID: stID, ItemName: "itemA"}]
			require.False(t, stillPresent, "revoked item must be removed from upstream_sync_scopes")

			hasItemA = true
			cfgVer = 3
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 3, NextDataSeq: 130, NextStatusSeq: 30,
			})
			_, _ = w.Write(b)
		default:
			if r.URL.Query().Get("wait") != "0" {
				cancel()
			}
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 3, NextDataSeq: 130, NextStatusSeq: 30,
			})
			_, _ = w.Write(b)
		}
	})

	srvUp := httptest.NewServer(muxUp)
	defer srvUp.Close()

	authUp, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srvUp.URL, Username: "jxu", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)

	err = relay.RunDownstreamSync(ctx, relay.DownstreamConfig{
		UpstreamID:  up.Id,
		BaseURL:     srvUp.URL,
		AuthClient:  authUp,
		EditLock:    &sync.Mutex{},
		FeedWaitSec: 1,
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, rebackfills, "re-granted item must backfill both status and data")

	his, err := db.GetDataHistory(stID, "itemA", 0, 20000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{{Value: 7.7, Millisecond: 8000}}, his)

	items, err := db.GetItems(stID)
	require.NoError(t, err)
	var gotA db.Item
	for _, it := range items {
		if it.Name == "itemA" {
			gotA = it
		}
	}
	require.Equal(t, common.Normal, gotA.Status)
	require.EqualValues(t, 8000, gotA.StatusChangedAt)
}

// Verifies two reconnect edge cases:
//  1. Upgrading an existing v2 downstream (empty upstream_sync_scopes, pre-existing station1) heals
//     station1's status without re-pulling station1's historical item_data, while a brand-new station2
//     granted while offline backfills BOTH status and item_data.
//  2. A 403 Forbidden during backfill (concurrent permission revoke race) triggers a clean config
//     refresh and recovery without failing the sync session.
func TestRelayUpgradeOfflineExpansionAnd403Recovery(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "jxu", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	st1ID := uuid.New()
	st2ID := uuid.New()

	// Pre-seed existing v2 cursor + existing station1 in upstream_stations, with EMPTY upstream_sync_scopes.
	require.NoError(t, db.SetUpstreamCursor(up.Id, upstreamLogID, 5000, 500))
	_, err := db.SyncStation(up.Id, db.Station{Id: st1ID, Identifier: "st1", Name: "Existing"})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu              sync.Mutex
		cfgVer          int64 = 1
		includeTempItem       = true
		rejectedOnce          = false
		dataBackfilled  []syncwire.BackfillTarget
	)

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		st2Items := []relay.ConfigItem{{StationId: st2ID, Name: "cond", Type: "conductivity", DeviceName: "d2"}}
		st2Avail := []string{"cond"}
		if includeTempItem {
			st2Items = append(st2Items, relay.ConfigItem{StationId: st2ID, Name: "revoked_midflight", Type: "t", DeviceName: "d2"})
			st2Avail = append(st2Avail, "revoked_midflight")
		}
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   cfgVer,
			LatestDataSeq:   5000,
			LatestStatusSeq: 500,
			Stations: []relay.ConfigStation{
				{
					Id: st1ID, Identifier: "st1", Name: "Existing", Cameras: json.RawMessage(`[]`),
					Devices: []db.Device{{StationId: st1ID, Name: "d1", Specs: json.RawMessage(`null`)}},
					Items:   []relay.ConfigItem{{StationId: st1ID, Name: "wl", Type: "water_level", DeviceName: "d1"}},
				},
				{
					Id: st2ID, Identifier: "st2", Name: "NewOffline", Cameras: json.RawMessage(`[]`),
					Devices: []db.Device{{StationId: st2ID, Name: "d2", Specs: json.RawMessage(`null`)}},
					Items:   st2Items,
				},
			},
			Available: common.UUIDStringsMap{st1ID: {"wl"}, st2ID: st2Avail},
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		// Simulate concurrent revoke on first status backfill attempt -> 403!
		if req.Kind == syncwire.BackfillKindStatus && !rejectedOnce {
			rejectedOnce = true
			includeTempItem = false
			cfgVer = 2
			w.WriteHeader(http.StatusForbidden)
			return
		}

		resp := syncwire.RelayBackfill{LogID: upstreamLogID, CompletedCount: len(req.Targets)}
		if req.Kind == syncwire.BackfillKindStatus {
			resp.StatusEvents = []syncwire.StatusEvent{
				{StationID: st1ID, ItemName: "wl", ChangedAt: 2000, Status: common.Normal},
				{StationID: st2ID, ItemName: "cond", ChangedAt: 3000, Status: common.Normal},
			}
		} else {
			dataBackfilled = append(dataBackfilled, req.Targets...)
			resp.Columns = []syncwire.DataColumn{{
				StationID: st2ID, ItemName: "cond", Timestamps: []int64{3000}, Values: []float64{33.3},
			}}
		}
		b, encErr := syncwire.EncodeRelayBackfill(resp)
		require.NoError(t, encErr)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wait") != "0" {
			cancel()
		}
		b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
			LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 5000, NextStatusSeq: 500,
		})
		_, _ = w.Write(b)
	})

	srvUp := httptest.NewServer(muxUp)
	defer srvUp.Close()

	authUp, err := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL: srvUp.URL, Username: "jxu", Password: "p", LoginPath: "/login", LoginTimeout: time.Second,
	})
	require.NoError(t, err)

	err = relay.RunDownstreamSync(ctx, relay.DownstreamConfig{
		UpstreamID:  up.Id,
		BaseURL:     srvUp.URL,
		AuthClient:  authUp,
		EditLock:    &sync.Mutex{},
		FeedWaitSec: 1,
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, rejectedOnce)

	// Existing station1 did NOT re-pull historical item_data; newly granted station2/cond DID!
	require.Equal(t, []syncwire.BackfillTarget{{StationID: st2ID, ItemName: "cond"}}, dataBackfilled)
	his, err := db.GetDataHistory(st2ID, "cond", 0, 10000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{{Value: 33.3, Millisecond: 3000}}, his)
}

type gpioTrackingNotifier struct {
	mu       sync.Mutex
	ingested []db.InsertedPoint
}

func (n *gpioTrackingNotifier) OnConfigChanged(_ common.UUIDStringsMap) {}

func (n *gpioTrackingNotifier) OnIngest(res db.IngestResult, _ map[uuid.UUID]string, _ relay.IngestHints) {
	n.mu.Lock()
	n.ingested = append(n.ingested, res.DataPoints...)
	n.mu.Unlock()
}

func (n *gpioTrackingNotifier) OnStatusCatchupDone(_ []db.InsertedStatusEvent, _ map[uuid.UUID]string) {
}

// Verifies:
//  1. GET /relay/config exposes IsGPIO=true for both type=="gpio_state" and custom-type NoStatus items,
//     and computes LatestDataSeq cleanly with DataDelaySec>0 inside a single REPEATABLE READ snapshot.
//  2. RunDownstreamSync initializes GPIO items to NoStatus on cold start (even with BackfillFromZero=false),
//     marks live feed and backfill points with IsGPIO=true, and advances items.status_changed_at.
func TestRelayGPIOEndToEndConfigFeedAndBackfill(t *testing.T) {
	resetRelayTestDB(t)

	// Part 1: Server-side ConfigHandler emits IsGPIO and enforces DataDelaySec via lateral query.
	st := db.Station{Identifier: "gpio_up", Name: "GPIO Upstream"}
	require.NoError(t, db.EditStation(&st))
	require.NoError(t, db.EditDevice(db.Device{StationId: st.Id, Name: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "inp2_gpio_state", Type: "gpio_state", DeviceName: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "door_sensor", Type: "door_contact", DeviceName: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "water_level", Type: "water_level", DeviceName: "dev1"}))

	oldTs := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Millisecond)
	freshTs := time.Now().UTC().Truncate(time.Millisecond)
	_, err := db.Ingest(
		[]db.IngestPoint{
			{StationID: st.Id, ItemName: "door_sensor", RecordedAt: oldTs, Value: 1, IsGPIO: true},
			{StationID: st.Id, ItemName: "water_level", RecordedAt: oldTs, Value: 1.5},
			{StationID: st.Id, ItemName: "water_level", RecordedAt: freshTs, Value: 2.5},
		},
		nil, nil, nil,
	)
	require.NoError(t, err)

	srv := &relay.Server{
		Auth: relay.AuthDeps{
			UsernameFromRequest: func(_ *http.Request) string { return "admin" },
			RoleFromRequest:     func(_ *http.Request) int { return auth.Admin },
		},
		DataDelaySec: func() time.Duration { return time.Hour },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+syncwire.RelayConfigPath, srv.ConfigHandler)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	resp, err := http.Get(httpSrv.URL + syncwire.RelayConfigPath)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var snap relay.ConfigSnapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&snap))
	// 2 old points (seq 1, 2) + 1 fresh point inside 1h delay window (seq 3) -> LatestDataSeq must be 2.
	require.EqualValues(t, 2, snap.LatestDataSeq)
	require.Len(t, snap.Stations, 1)
	gotIsGPIO := make(map[string]bool)
	for _, it := range snap.Stations[0].Items {
		gotIsGPIO[it.Name] = it.IsGPIO
	}
	require.True(t, gotIsGPIO["inp2_gpio_state"])
	require.True(t, gotIsGPIO["door_sensor"])
	require.False(t, gotIsGPIO["water_level"])

	// Part 2: Downstream relay applies IsGPIO across cold-start, live feed, and dynamic backfill.
	resetRelayTestDB(t)
	up := db.Upstream{Username: "u", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu             sync.Mutex
		cfgVer         int64 = 1
		includeNewGPIO       = false
		feedCalls            = 0
	)
	notifier := &gpioTrackingNotifier{}

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		items := []relay.ConfigItem{
			// Custom type relies on IsGPIO=true metadata.
			{StationId: stID, Name: "door_sensor", Type: "door_contact", DeviceName: "d1", IsGPIO: true},
			// Backward-compat: older upstream omits IsGPIO, downstream still detects type=="gpio_state".
			{StationId: stID, Name: "inp2_gpio_state", Type: "gpio_state", DeviceName: "d1", IsGPIO: false},
			{StationId: stID, Name: "water_level", Type: "water_level", DeviceName: "d1"},
		}
		avail := []string{"door_sensor", "inp2_gpio_state", "water_level"}
		if includeNewGPIO {
			items = append(items, relay.ConfigItem{StationId: stID, Name: "hatch_gpio", Type: "custom_switch", DeviceName: "d1", IsGPIO: true})
			avail = append(avail, "hatch_gpio")
		}
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   cfgVer,
			LatestDataSeq:   10,
			LatestStatusSeq: 1,
			Stations: []relay.ConfigStation{{
				Id:         stID,
				Identifier: "gpio_st",
				Name:       "GPIO St",
				Cameras:    json.RawMessage(`[]`),
				Devices:    []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items:      items,
			}},
			Available: common.UUIDStringsMap{stID: avail},
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		resp := syncwire.RelayBackfill{LogID: upstreamLogID, CompletedCount: len(req.Targets)}
		if req.Kind == syncwire.BackfillKindData {
			resp.Columns = []syncwire.DataColumn{{
				StationID:  stID,
				ItemName:   "hatch_gpio",
				Timestamps: []int64{4000},
				Values:     []float64{1},
			}}
		}
		b, encErr := syncwire.EncodeRelayBackfill(resp)
		require.NoError(t, encErr)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		feedCalls++
		switch feedCalls {
		case 1:
			// Verify cold-start initialized both GPIO items to NoStatus even before any feed points arrive!
			items, gErr := db.GetItems(stID)
			require.NoError(t, gErr)
			stByName := make(map[string]common.Status)
			for _, it := range items {
				stByName[it.Name] = it.Status
			}
			require.Equal(t, common.NoStatus, stByName["door_sensor"])
			require.Equal(t, common.NoStatus, stByName["inp2_gpio_state"])

			// Deliver live feed points for both GPIO items + normal sensor, and trigger config bump adding hatch_gpio.
			includeNewGPIO = true
			cfgVer = 2
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   13,
				NextStatusSeq: 1,
				Columns: []syncwire.DataColumn{
					{StationID: stID, ItemName: "door_sensor", Timestamps: []int64{5000}, Values: []float64{0}},
					{StationID: stID, ItemName: "inp2_gpio_state", Timestamps: []int64{5000}, Values: []float64{1}},
					{StationID: stID, ItemName: "water_level", Timestamps: []int64{5000}, Values: []float64{2.1}},
				},
			})
			_, _ = w.Write(b)
		default:
			if r.URL.Query().Get("wait") != "0" {
				cancel()
			}
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 13, NextStatusSeq: 1,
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
		UpstreamID:       up.Id,
		BaseURL:          srvUp.URL,
		AuthClient:       authUp,
		EditLock:         &sync.Mutex{},
		Notifier:         notifier,
		BackfillFromZero: false,
		FeedWaitSec:      1,
	})
	require.ErrorIs(t, err, context.Canceled)

	items, err := db.GetItems(stID)
	require.NoError(t, err)
	itemByName := make(map[string]db.Item)
	for _, it := range items {
		itemByName[it.Name] = it
	}
	require.Equal(t, common.NoStatus, itemByName["door_sensor"].Status)
	require.Equal(t, custype.UnixMs(5000), itemByName["door_sensor"].StatusChangedAt)
	require.Equal(t, common.NoStatus, itemByName["inp2_gpio_state"].Status)
	require.Equal(t, custype.UnixMs(5000), itemByName["inp2_gpio_state"].StatusChangedAt)
	require.Equal(t, common.NoStatus, itemByName["hatch_gpio"].Status)
	require.Equal(t, custype.UnixMs(4000), itemByName["hatch_gpio"].StatusChangedAt)

	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	isGPIOByPoint := make(map[string]bool)
	for _, pt := range notifier.ingested {
		isGPIOByPoint[pt.ItemName] = pt.IsGPIO
	}
	require.True(t, isGPIOByPoint["door_sensor"])
	require.True(t, isGPIOByPoint["inp2_gpio_state"])
	require.True(t, isGPIOByPoint["hatch_gpio"])
	require.False(t, isGPIOByPoint["water_level"])
}

// Verifies that when a /relay/feed response carries BOTH a bumped config_version AND data/status
// for a newly granted station that does not exist yet in the downstream database, RunDownstreamSync
// refreshes /relay/config BEFORE calling db.Ingest (preventing a Postgres FK violation).
func TestRelayFeedConfigRefreshBeforeIngestNewStation(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "u", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	st1ID := uuid.New()
	st2ID := uuid.New()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu       sync.Mutex
		hasSt2         = false
		cfgVer   int64 = 1
		feedCall       = 0
	)

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		stations := []relay.ConfigStation{{
			Id: st1ID, Identifier: "st1", Name: "St 1", Cameras: json.RawMessage(`[]`),
			Devices: []db.Device{{StationId: st1ID, Name: "d1", Specs: json.RawMessage(`null`)}},
			Items:   []relay.ConfigItem{{StationId: st1ID, Name: "wl1", Type: "water_level", DeviceName: "d1"}},
		}}
		avail := common.UUIDStringsMap{st1ID: {"wl1"}}
		if hasSt2 {
			stations = append(stations, relay.ConfigStation{
				Id: st2ID, Identifier: "st2", Name: "Brand New St 2", Cameras: json.RawMessage(`[]`),
				Devices: []db.Device{{StationId: st2ID, Name: "d2", Specs: json.RawMessage(`null`)}},
				Items:   []relay.ConfigItem{{StationId: st2ID, Name: "wl2", Type: "water_level", DeviceName: "d2"}},
			})
			avail[st2ID] = []string{"wl2"}
		}
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   cfgVer,
			LatestDataSeq:   10,
			LatestStatusSeq: 1,
			Stations:        stations,
			Available:       avail,
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		b, encErr := syncwire.EncodeRelayBackfill(syncwire.RelayBackfill{
			LogID:          upstreamLogID,
			CompletedCount: len(req.Targets),
		})
		require.NoError(t, encErr)
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		feedCall++
		if feedCall == 1 {
			// Grant st2 AND include st2's live data + status in the VERY SAME feed response.
			hasSt2 = true
			cfgVer = 2
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 2,
				NextDataSeq:   11,
				NextStatusSeq: 2,
				Columns: []syncwire.DataColumn{{
					StationID:  st2ID,
					ItemName:   "wl2",
					Timestamps: []int64{9000},
					Values:     []float64{4.2},
				}},
				StatusEvents: []syncwire.StatusEvent{{
					StationID: st2ID,
					ItemName:  "",
					ChangedAt: 9000,
					Status:    common.Normal,
				}},
			})
			_, _ = w.Write(b)
			return
		}
		if r.URL.Query().Get("wait") != "0" {
			cancel()
		}
		b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
			LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 11, NextStatusSeq: 2,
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
		UpstreamID:  up.Id,
		BaseURL:     srvUp.URL,
		AuthClient:  authUp,
		EditLock:    &sync.Mutex{},
		FeedWaitSec: 1,
	})
	require.ErrorIs(t, err, context.Canceled)

	his, err := db.GetDataHistory(st2ID, "wl2", 0, 20000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{{Value: 4.2, Millisecond: 9000}}, his)

	st2, err := db.GetStationByID(st2ID)
	require.NoError(t, err)
	require.Equal(t, common.Normal, st2.Status)
}

// Verifies that an unrelated config_version bump (even one that introduces an alphabetically
// earlier item) during multi-page historical data backfill preserves the active target's keyset
// cursor instead of restarting backfill from page 1.
func TestRelayDataBackfillPreservesCursorAcrossUnrelatedConfigBump(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "u", Password: "p", Url: "http://127.0.0.1:1"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu           sync.Mutex
		cfgVer       int64 = 1
		includeItemA       = false
		dataReqs     []syncwire.RelayBackfillRequest
		feedCalls    = 0
	)

	muxUp := http.NewServeMux()
	muxUp.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		items := []relay.ConfigItem{{StationId: stID, Name: "item_z", Type: "water_level", DeviceName: "d1"}}
		avail := []string{"item_z"}
		if includeItemA {
			items = append(items, relay.ConfigItem{StationId: stID, Name: "item_a", Type: "water_level", DeviceName: "d1"})
			avail = append(avail, "item_a")
		}
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   cfgVer,
			LatestDataSeq:   50,
			LatestStatusSeq: 5,
			Stations: []relay.ConfigStation{{
				Id:         stID,
				Identifier: "bf_st",
				Name:       "Backfill St",
				Cameras:    json.RawMessage(`[]`),
				Devices:    []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items:      items,
			}},
			Available: common.UUIDStringsMap{stID: avail},
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req syncwire.RelayBackfillRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		if req.Kind == syncwire.BackfillKindStatus {
			b, encErr := syncwire.EncodeRelayBackfill(syncwire.RelayBackfill{
				LogID:          upstreamLogID,
				CompletedCount: len(req.Targets),
			})
			require.NoError(t, encErr)
			_, _ = w.Write(b)
			return
		}

		dataReqs = append(dataReqs, req)
		switch len(dataReqs) {
		case 1:
			// Page 1 of item_z: return partial page with cursor at 1000ms (1_000_000µs).
			b, encErr := syncwire.EncodeRelayBackfill(syncwire.RelayBackfill{
				LogID:          upstreamLogID,
				CompletedCount: 0,
				HasMore:        true,
				HasNextCursor:  true,
				NextAfterMicro: 1_000_000,
				Columns: []syncwire.DataColumn{{
					StationID:  stID,
					ItemName:   "item_z",
					Timestamps: []int64{1000},
					Values:     []float64{1.0},
				}},
			})
			require.NoError(t, encErr)
			_, _ = w.Write(b)
		case 2:
			// Page 2 MUST continue item_z from AfterMicro=1_000_000 even after item_a was added!
			b, encErr := syncwire.EncodeRelayBackfill(syncwire.RelayBackfill{
				LogID:          upstreamLogID,
				CompletedCount: len(req.Targets),
				Columns: []syncwire.DataColumn{
					{StationID: stID, ItemName: "item_z", Timestamps: []int64{2000}, Values: []float64{2.0}},
					{StationID: stID, ItemName: "item_a", Timestamps: []int64{3000}, Values: []float64{3.0}},
				},
			})
			require.NoError(t, encErr)
			_, _ = w.Write(b)
		default:
			t.Fatalf("unexpected extra data backfill request #%d", len(dataReqs))
		}
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		feedCalls++
		if feedCalls == 1 {
			// Mid-backfill config_version bump adding item_a (sorts before item_z!).
			includeItemA = true
			cfgVer = 2
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 50, NextStatusSeq: 5,
			})
			_, _ = w.Write(b)
			return
		}
		if r.URL.Query().Get("wait") != "0" {
			cancel()
		}
		b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
			LogID: upstreamLogID, ConfigVersion: 2, NextDataSeq: 50, NextStatusSeq: 5,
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
		EditLock:         &sync.Mutex{},
		BackfillFromZero: true,
		FeedWaitSec:      1,
	})
	require.ErrorIs(t, err, context.Canceled)

	require.Len(t, dataReqs, 2)
	require.False(t, dataReqs[0].HasAfter)
	require.Equal(t, "item_z", dataReqs[0].Targets[0].ItemName)

	require.True(t, dataReqs[1].HasAfter, "cursor must be preserved across unrelated config_version bump")
	require.EqualValues(t, 1_000_000, dataReqs[1].AfterMicro)
	require.Equal(t, "item_z", dataReqs[1].Targets[0].ItemName, "active target must remain at index 0")
	require.Equal(t, "item_a", dataReqs[1].Targets[1].ItemName)

	hisZ, err := db.GetDataHistory(stID, "item_z", 0, 10000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{{Value: 1.0, Millisecond: 1000}, {Value: 2.0, Millisecond: 2000}}, hisZ)
	hisA, err := db.GetDataHistory(stID, "item_a", 0, 10000)
	require.NoError(t, err)
	require.Equal(t, []common.DataTimeStruct{{Value: 3.0, Millisecond: 3000}}, hisA)
}

func TestRelayFeedFoldsUnauthorizedCursorAdvancesDuringLongPoll(t *testing.T) {
	resetRelayTestDB(t)

	st := db.Station{Identifier: "fold-st", Name: "Fold Station"}
	require.NoError(t, db.EditStation(&st))
	require.NoError(t, db.EditDevice(db.Device{StationId: st.Id, Name: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "water_level", Type: "water_level", DeviceName: "dev1"}))
	require.NoError(t, db.EditItem(db.Item{StationId: st.Id, Name: "rpi_cpu_temp", Type: "cpu_temp", DeviceName: "dev1"}))

	const relayUser = "fold_user"
	_, err := db.TideDB.Exec(`delete from users where username = $1`, relayUser)
	require.NoError(t, err)
	_, err = db.TideDB.Exec(`insert into users(username, role) values ($1, $2)`, relayUser, auth.NormalUser)
	require.NoError(t, err)
	_, err = db.TideDB.Exec(
		`insert into permissions_item_data(username, station_id, item_name) values ($1, $2, 'water_level')`,
		relayUser, st.Id,
	)
	require.NoError(t, err)

	notifier := relay.NewFeedNotifier()
	srv := &relay.Server{
		Auth: relay.AuthDeps{
			UsernameFromRequest: func(r *http.Request) string { return r.Header.Get("X-Test-User") },
			RoleFromRequest:     func(*http.Request) int { return auth.NormalUser },
		},
		Notifier: notifier,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+syncwire.RelayFeedPath, srv.FeedHandler)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	// 1. Unauthorized writes during a long-poll must NOT break wait=2 early; once the
	// wait deadline expires, one response carries the folded NextDataSeq past them.
	start := time.Now()
	req1, err := http.NewRequest(http.MethodGet, httpSrv.URL+syncwire.RelayFeedPath+"?data_after=0&status_after=0&wait=1", nil)
	require.NoError(t, err)
	req1.Header.Set("X-Test-User", relayUser)

	errCh := make(chan error, 1)
	go func() {
		for i := 0; i < 3; i++ {
			time.Sleep(100 * time.Millisecond)
			_, ingErr := db.Ingest([]db.IngestPoint{{
				StationID:  st.Id,
				ItemName:   "rpi_cpu_temp",
				RecordedAt: time.UnixMilli(int64(1000 + i*1000)),
				Value:      45.0 + float64(i),
			}}, nil, nil, nil)
			if ingErr != nil {
				errCh <- ingErr
				return
			}
			notifier.Notify()
		}
		errCh <- nil
	}()

	resp1, err := http.DefaultClient.Do(req1)
	require.NoError(t, err)
	elapsed := time.Since(start)
	defer func() { _ = resp1.Body.Close() }()
	require.NoError(t, <-errCh)
	require.Equal(t, http.StatusOK, resp1.StatusCode)
	require.GreaterOrEqual(t, elapsed, 800*time.Millisecond, "unauthorized rows must not interrupt long-poll with empty frames")

	raw1, err := io.ReadAll(resp1.Body)
	require.NoError(t, err)
	feed1, err := syncwire.DecodeRelayFeed(raw1)
	require.NoError(t, err)
	require.Empty(t, feed1.Columns)
	require.EqualValues(t, 3, feed1.NextDataSeq, "final timeout frame must carry folded cursor past all 3 unauthorized rows")

	// 2. Unauthorized write followed by an authorized write returns immediately upon the
	// authorized write with the cursor folded past both.
	start2 := time.Now()
	req2, err := http.NewRequest(
		http.MethodGet,
		httpSrv.URL+syncwire.RelayFeedPath+"?data_after="+strconv.FormatInt(feed1.NextDataSeq, 10)+"&status_after=0&wait=5",
		nil,
	)
	require.NoError(t, err)
	req2.Header.Set("X-Test-User", relayUser)

	errCh2 := make(chan error, 1)
	go func() {
		time.Sleep(80 * time.Millisecond)
		if _, ingErr := db.Ingest([]db.IngestPoint{{
			StationID:  st.Id,
			ItemName:   "rpi_cpu_temp",
			RecordedAt: time.UnixMilli(5000),
			Value:      49.0,
		}}, nil, nil, nil); ingErr != nil {
			errCh2 <- ingErr
			return
		}
		notifier.Notify()

		time.Sleep(150 * time.Millisecond)
		if _, ingErr := db.Ingest([]db.IngestPoint{{
			StationID:  st.Id,
			ItemName:   "water_level",
			RecordedAt: time.UnixMilli(6000),
			Value:      1.23,
		}}, nil, nil, nil); ingErr != nil {
			errCh2 <- ingErr
			return
		}
		notifier.Notify()
		errCh2 <- nil
	}()

	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	elapsed2 := time.Since(start2)
	defer func() { _ = resp2.Body.Close() }()
	require.NoError(t, <-errCh2)
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	require.GreaterOrEqual(t, elapsed2, 180*time.Millisecond, "must wait through unauthorized write until authorized point commits")
	require.Less(t, elapsed2, 3*time.Second, "must wake immediately once authorized point commits")

	raw2, err := io.ReadAll(resp2.Body)
	require.NoError(t, err)
	feed2, err := syncwire.DecodeRelayFeed(raw2)
	require.NoError(t, err)
	require.Len(t, feed2.Columns, 1)
	require.Equal(t, "water_level", feed2.Columns[0].ItemName)
	require.Equal(t, []float64{1.23}, feed2.Columns[0].Values)
	require.EqualValues(t, 5, feed2.NextDataSeq)
}

func TestRelayDownstreamCursorOnlyAdvanceUpdatesUpstreams(t *testing.T) {
	resetRelayTestDB(t)

	up := db.Upstream{Username: "u", Password: "p", Url: "http://upstream.cursoronly"}
	require.NoError(t, db.EditUpstream(&up))

	upstreamLogID := uuid.New()
	stID := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var feedCalls int
	muxUp := http.NewServeMux()
	muxUp.HandleFunc("POST /login", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok"})
	})
	muxUp.HandleFunc("GET "+syncwire.RelayConfigPath, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(relay.ConfigSnapshot{
			LogID:           upstreamLogID,
			ConfigVersion:   1,
			LatestDataSeq:   10,
			LatestStatusSeq: 2,
			Stations: []relay.ConfigStation{{
				Id: stID, Identifier: "st-cur", Name: "St Cur",
				Devices: []db.Device{{StationId: stID, Name: "dev1"}},
				Items:   []relay.ConfigItem{{StationId: stID, Name: "wl", Type: "water_level", DeviceName: "dev1"}},
			}},
			Available: common.UUIDStringsMap{stID: {"wl"}},
		})
	})
	muxUp.HandleFunc("POST "+syncwire.RelayBackfillPath, func(w http.ResponseWriter, _ *http.Request) {
		b, _ := syncwire.EncodeRelayBackfill(syncwire.RelayBackfill{LogID: upstreamLogID, CompletedCount: 2})
		_, _ = w.Write(b)
	})
	muxUp.HandleFunc("GET "+syncwire.RelayFeedPath, func(w http.ResponseWriter, _ *http.Request) {
		feedCalls++
		if feedCalls == 1 {
			// Empty payload advancing only cursors.
			b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         upstreamLogID,
				ConfigVersion: 1,
				NextDataSeq:   42,
				NextStatusSeq: 9,
			})
			_, _ = w.Write(b)
			return
		}
		cancel()
		b, _ := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
			LogID:         upstreamLogID,
			ConfigVersion: 1,
			NextDataSeq:   42,
			NextStatusSeq: 9,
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
		UpstreamID:  up.Id,
		BaseURL:     srvUp.URL,
		AuthClient:  authUp,
		EditLock:    &sync.Mutex{},
		FeedWaitSec: 1,
	})
	require.ErrorIs(t, err, context.Canceled)

	gotLogID, ok, dataCur, statusCur, err := db.GetUpstreamCursor(up.Id)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, upstreamLogID, gotLogID)
	require.EqualValues(t, 42, dataCur)
	require.EqualValues(t, 9, statusCur)
}

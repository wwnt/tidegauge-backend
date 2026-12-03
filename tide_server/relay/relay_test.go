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
	mu          sync.Mutex
	availCalls  int
	ingestCount int
}

func (n *fakeDownstreamNotifier) OnConfigChanged(_ common.UUIDStringsMap) {
	n.mu.Lock()
	n.availCalls++
	n.mu.Unlock()
}

func (n *fakeDownstreamNotifier) OnIngest(res db.IngestResult, _ map[uuid.UUID]string) {
	n.mu.Lock()
	n.ingestCount += len(res.DataPoints) + len(res.StatusEvents)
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
			LogID:         upstreamLogID,
			ConfigVersion: 1,
			Stations: []db.StationFullInfo{{
				Station: db.Station{Id: stID, Identifier: "up_st", Name: "Upstream St", Cameras: json.RawMessage(`["cam"]`), Status: common.Normal, StatusChangedAt: 1000},
				Devices: []db.Device{{StationId: stID, Name: "d1", Specs: json.RawMessage(`null`)}},
				Items:   []db.Item{{StationId: stID, Name: "water_level", Type: "water_level", DeviceName: "d1"}},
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

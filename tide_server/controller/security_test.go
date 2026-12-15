package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"tide/internal/common"
	"tide/internal/pubsub"
	"tide/tide_server/auth"
	"tide/tide_server/db"
	"tide/tide_server/test"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/stretchr/testify/require"
)

func doJSON(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, path, reader)
	require.NoError(t, err)
	addJsonContentHeader(req)
	if token != "" {
		addAuthorization(req, token)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func login(t *testing.T, username, password string) (int, string) {
	t.Helper()
	w := doJSON(t, http.MethodPost, "/auth/login", "", loginRequest{
		Username: username,
		Password: password,
	})
	if w.Code != http.StatusOK {
		return w.Code, ""
	}
	var resp loginTokenResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp.AccessToken
}

func userRole(t *testing.T, username string) (int, bool) {
	t.Helper()
	user, err := userManager.GetUser(username)
	if err != nil {
		return 0, false
	}
	return user.Role, true
}

// 待审批/被禁用的账号（role -1）既不能登录，也不能凭旧令牌访问接口，更不能调用管理员接口提权。
func TestDisabledAccountCannotAuthenticateOrEscalate(t *testing.T) {
	const (
		pending  = "sec_pending"
		password = "pending-pass"
		minted   = "sec_minted_admin"
	)
	t.Cleanup(func() {
		_ = userManager.DelUser(pending)
		_ = userManager.DelUser(minted)
	})
	_ = userManager.DelUser(pending)
	_ = userManager.DelUser(minted)

	w := doJSON(t, http.MethodPost, "/auth/register", "", registerRequest{Username: pending, Password: password})
	require.Equal(t, http.StatusCreated, w.Code)

	// 同名再申请一次必须是明确的 409 Conflict RFC 9457 错误，而不是 200 空响应。
	w = doJSON(t, http.MethodPost, "/auth/register", "", registerRequest{Username: pending, Password: "other"})
	requireProblem(t, w, http.StatusConflict, errCodeUsernameExists)

	code, _ := login(t, pending, password)
	require.Equal(t, http.StatusUnauthorized, code, "a pending account must not be able to log in")

	// 审批通过后可以登录，拿到一个有效令牌。
	code, adminToken := login(t, test.AdminUsername, test.AdminPassword)
	require.Equal(t, http.StatusOK, code)
	w = doJSON(t, http.MethodPost, "/users/applications/approve", adminToken, usernamesRequest{Usernames: []string{pending}})
	require.Equal(t, http.StatusNoContent, w.Code)
	code, userToken := login(t, pending, password)
	require.Equal(t, http.StatusOK, code)

	// 普通用户不能调用管理员新建用户接口。
	w = doJSON(t, http.MethodPost, "/users", userToken, auth.User{
		UserBaseInfo:  auth.UserBaseInfo{Username: minted, Password: "x"},
		UserAuthority: auth.UserAuthority{Role: auth.Admin},
	})
	requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
	_, exists := userRole(t, minted)
	require.False(t, exists, "a normal user must not be able to create accounts")

	// 普通用户只能通过 PUT /auth/me 修改自己的密码/邮箱。
	w = doJSON(t, http.MethodPut, "/auth/me", userToken, updateCurrentUserRequest{Email: "p@example.com", Password: "x"})
	require.Equal(t, http.StatusOK, w.Code)
	code, userToken = login(t, pending, "x")
	require.Equal(t, http.StatusOK, code)

	// 管理员把该用户禁用：旧令牌立即失效，重新登录也不行。
	w = doJSON(t, http.MethodPut, "/users/"+pending, adminToken, updateUserRequest{
		Email: "p@example.com",
		Role:  auth.DisabledUser,
	})
	require.Equal(t, http.StatusOK, w.Code)
	role, exists := userRole(t, pending)
	require.True(t, exists)
	require.Equal(t, auth.DisabledUser, role)

	w = doJSON(t, http.MethodGet, "/auth/me", userToken, nil)
	requireProblem(t, w, http.StatusForbidden, errCodeAccountDisabled)

	// 关键：禁用账号凭旧令牌调用管理接口必须返回 403。
	w = doJSON(t, http.MethodPost, "/users", userToken, auth.User{
		UserBaseInfo:  auth.UserBaseInfo{Username: minted, Password: "x"},
		UserAuthority: auth.UserAuthority{Role: auth.Admin},
	})
	requireProblem(t, w, http.StatusForbidden, errCodeAccountDisabled)
	_, exists = userRole(t, minted)
	require.False(t, exists, "a disabled account must not be able to mint an admin")

	code, _ = login(t, pending, "x")
	require.Equal(t, http.StatusUnauthorized, code, "a disabled account must not be able to log in again")
}

func TestPprofRequiresAdmin(t *testing.T) {
	w := doJSON(t, http.MethodGet, "/debug/pprof/cmdline", "", nil)
	requireProblem(t, w, http.StatusUnauthorized, errCodeUnauthorized)

	code, adminToken := login(t, test.AdminUsername, test.AdminPassword)
	require.Equal(t, http.StatusOK, code)
	w = doJSON(t, http.MethodGet, "/debug/pprof/cmdline", adminToken, nil)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestRequestBodyLimit(t *testing.T) {
	huge := `{"username":"sec_big","password":"` + strings.Repeat("a", maxRequestBodyBytes+1) + `"}`
	req, err := http.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(huge))
	require.NoError(t, err)
	addJsonContentHeader(req)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	requireProblem(t, w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge)
	_, exists := userRole(t, "sec_big")
	require.False(t, exists)
}

func TestUpstreamsHidePasswordAndReturnID(t *testing.T) {
	truncateDB(t)
	code, adminToken := login(t, test.AdminUsername, test.AdminPassword)
	require.Equal(t, http.StatusOK, code)

	w := doJSON(t, http.MethodPost, "/upstreams", adminToken, upstreamRequest{
		Username: "relay-user",
		Password: "relay-secret",
		Url:      "http://127.0.0.1:1",
	})
	require.Equal(t, http.StatusCreated, w.Code)
	require.NotContains(t, w.Body.String(), "relay-secret")
	var created upstreamResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
	require.Greater(t, created.Id, 0)
	require.Equal(t, "relay-user", created.Username)

	t.Cleanup(func() {
		_ = doJSON(t, http.MethodDelete, "/upstreams/"+strconv.Itoa(created.Id), adminToken, nil)
	})

	w = doJSON(t, http.MethodGet, "/upstreams", adminToken, nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "relay-secret")

	var got []upstreamResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got, 1)
	require.Equal(t, created.Id, got[0].Id)
	require.Equal(t, "relay-user", got[0].Username)
}

// GET /stations/public 无需鉴权，但只能返回 id/name/location，不得泄露 IP、合作伙伴联系方式、摄像头、同步令牌等敏感字段，
// 且已软删除的站点不可见；GET /stations 仍必须要求鉴权。
func TestPublicStationsEndpointExposesOnlySafeFields(t *testing.T) {
	truncateDB(t)

	// Unauthenticated GET /stations must remain protected.
	w := doJSON(t, http.MethodGet, "/stations", "", nil)
	requireProblem(t, w, http.StatusUnauthorized, errCodeUnauthorized)

	// Empty list serializes as [] rather than null.
	w = doJSON(t, http.MethodGet, "/stations/public", "", nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "[]", strings.TrimSpace(w.Body.String()))

	code, adminToken := login(t, test.AdminUsername, test.AdminPassword)
	require.Equal(t, http.StatusOK, code)

	w = doJSON(t, http.MethodPost, "/stations", adminToken, stationWriteRequest{
		Identifier: "pub-active",
		Name:       "Lagos",
		Location:   json.RawMessage(`{"name":"Lagos, Nigeria","position":"6.418,3.410"}`),
		Partner:    json.RawMessage(`{"name":"secret@partner.example","contact":"+234-555-0100"}`),
	})
	require.Equal(t, http.StatusCreated, w.Code)
	var active db.Station
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &active))
	require.NoError(t, db.EditStationNotSync(active.Id, "10.99.88.77"))
	require.NoError(t, db.SetStationSyncToken(active.Id, "super-secret-sync-token"))
	_, err := db.SyncStationCannotEdit(active.Id, json.RawMessage(`["cam-secret"]`))
	require.NoError(t, err)

	w = doJSON(t, http.MethodPost, "/stations", adminToken, stationWriteRequest{
		Identifier: "pub-deleted",
		Name:       "Removed Station",
		Location:   json.RawMessage(`{"name":"Gone","position":"0,0"}`),
	})
	require.Equal(t, http.StatusCreated, w.Code)
	var deleted db.Station
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &deleted))
	w = doJSON(t, http.MethodDelete, "/stations/"+deleted.Id.String(), adminToken, nil)
	require.Equal(t, http.StatusNoContent, w.Code)

	w = doJSON(t, http.MethodGet, "/stations/public", "", nil)
	require.Equal(t, http.StatusOK, w.Code)
	raw := w.Body.String()
	require.NotContains(t, raw, "10.99.88.77")
	require.NotContains(t, raw, "secret@partner.example")
	require.NotContains(t, raw, "+234-555-0100")
	require.NotContains(t, raw, "super-secret-sync-token")
	require.NotContains(t, raw, "cam-secret")
	require.NotContains(t, raw, "pub-active")
	require.NotContains(t, raw, "Removed Station")

	var rows []map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rows))
	require.Len(t, rows, 1)
	require.Equal(t, active.Id.String(), rows[0]["id"])
	require.Equal(t, "Lagos", rows[0]["name"])
	require.Equal(t, map[string]any{"name": "Lagos, Nigeria", "position": "6.418,3.410"}, rows[0]["location"])
	require.Len(t, rows[0], 3, "only id, name, and location may be exposed publicly")
}

// PUT /permissions/{username} 不带 scopes（或为 null）表示"清空权限"，不能被 hub 当成"不限制"。
func TestEditPermissionNullScopesRevokesLiveSubscriptions(t *testing.T) {
	const username = "sec_scopes"
	t.Cleanup(func() { _ = userManager.DelUser(username) })
	_ = userManager.DelUser(username)
	require.NoError(t, userManager.AddUser(auth.User{
		UserBaseInfo:  auth.UserBaseInfo{Username: username, Password: "p"},
		UserAuthority: auth.UserAuthority{Role: auth.NormalUser},
	}))

	stationItem := common.StationItemStruct{StationId: uuid.New(), ItemName: "sec_item"}
	subscriber := pubsub.NewSubscriber(10, nil)
	hub.TrackSubscriber(username, subscriber, connTypeWebBrowser)
	t.Cleanup(func() { hub.UntrackSubscriber(username, subscriber) })
	hub.Subscribe(BrokerData, subscriber, uuidStringsMapToTopics(common.UUIDStringsMap{stationItem.StationId: {stationItem.ItemName}}))
	t.Cleanup(func() { hub.Unsubscribe(BrokerData, subscriber) })

	hub.Publish(BrokerData, "before", stationItem)
	require.Equal(t, "before", <-subscriber.Ch, "sanity check: the subscription is live before the edit")

	code, adminToken := login(t, test.AdminUsername, test.AdminPassword)
	require.Equal(t, http.StatusOK, code)
	w := doJSON(t, http.MethodPut, "/permissions/"+username, adminToken, map[string]any{})
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "{}", strings.TrimSpace(w.Body.String()))

	hub.Publish(BrokerData, "after", stationItem)
	require.Empty(t, subscriber.Ch, "clearing a user's permissions must drop their live data subscription")
}

// 删除/修改上游会取消 upstream.ctx；已经建立的 v1 中继会话必须随之结束，
// 不能继续从被删除的上游接收数据。
func TestHandleSyncClientConnStopsWhenUpstreamCanceled(t *testing.T) {
	truncateDB(t)
	upstream := db.Upstream{Username: "cancel-user", Password: "p", Url: "http://127.0.0.1:3"}
	require.NoError(t, db.EditUpstream(&upstream))

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	t.Cleanup(func() { _ = serverConn.Close() })

	serverSession, err := yamux.Server(serverConn, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })
	go func() {
		for {
			if _, err := serverSession.Accept(); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleSyncClientConn(clientConn, &upstreamSyncState{config: upstream, ctx: ctx, cancel: cancel})
	}()

	select {
	case <-done:
		t.Fatal("the sync session ended before the upstream was canceled")
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceling the upstream did not end its established sync session")
	}
}

// v1 中继客户端连续收到的事件必须各自保有自己的内容：消息体按引用发布给订阅者，
// 解码缓冲区不能在两条消息之间复用。
func TestIncrementSyncConfigClientDoesNotAliasMessageBodies(t *testing.T) {
	truncateDB(t)
	upstream := db.Upstream{Username: "alias-user", Password: "p", Url: "http://127.0.0.1:2"}
	require.NoError(t, db.EditUpstream(&upstream))
	stationID := uuid.New()
	_, err := db.SyncStation(upstream.Id, db.Station{Id: stationID, Identifier: "alias-station", Name: "alias"})
	require.NoError(t, err)

	subscriber := pubsub.NewSubscriber(8, nil)
	received := subscriber.Ch
	hub.Subscribe(BrokerStatus, subscriber, nil)
	t.Cleanup(func() { hub.Unsubscribe(BrokerStatus, subscriber) })

	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		incrementSyncConfigClient(client, &upstreamSyncState{config: upstream})
	}()

	const events = 3
	encoder := json.NewEncoder(server)
	for i := 1; i <= events; i++ {
		require.NoError(t, encoder.Encode(SendMsgStruct{Type: kMsgUpdateStationStatus, Body: common.StationStatusStruct{
			StationId:  stationID,
			Identifier: "alias-station",
			StatusChangeStruct: common.StatusChangeStruct{
				Status:    strings.Repeat("s", i*7),
				ChangedAt: 1000,
			},
		}}))
	}
	_ = server.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("incrementSyncConfigClient did not return after the stream closed")
	}

	for i := 1; i <= events; i++ {
		var raw any
		select {
		case raw = <-received:
		case <-time.After(2 * time.Second):
			t.Fatalf("event %d was not published", i)
		}
		msg, ok := raw.(SendMsgStruct)
		require.True(t, ok)
		payload, err := json.Marshal(msg.Body)
		require.NoErrorf(t, err, "event %d body is no longer valid JSON", i)
		var body common.StationStatusStruct
		require.NoError(t, json.Unmarshal(payload, &body))
		require.Equalf(t, strings.Repeat("s", i*7), body.Status, "event %d carries another event's body", i)
	}
}

package controller

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"slices"

	"tide/internal/gnsssync"
	"tide/internal/syncwire"
	"tide/tide_server/auth"

	"github.com/coder/websocket"
)

const syncPath = "/sync"
const loginPath = "/login"
const cameraLatestSnapshotPath = "/cameraLatestSnapshot"

type Middleware func(http.Handler) http.Handler

func chain(h http.Handler, middlewares ...Middleware) http.Handler {
	for _, middleware := range slices.Backward(middlewares) {
		h = middleware(h)
	}
	return h
}

func setupRouter() http.Handler {
	mux := http.NewServeMux()
	handle := func(method string, path string, h http.HandlerFunc, middlewares ...Middleware) {
		pattern := path
		if method != "" {
			pattern = method + " " + path
		}
		mux.Handle(pattern, chain(h, middlewares...))
	}
	authMW := []Middleware{validateMiddleware}
	adminMW := []Middleware{validateMiddleware, validateAdminMiddleware}

	// External sea data routes (public BigScreen).
	handle(http.MethodGet, "/sea/altimetry/{table_name}", GetSateAltimetry)
	handle(http.MethodGet, "/sea/levels", GetSeaLevel)
	handle(http.MethodGet, "/sea/gloss", GetGlossDataList)
	handle(http.MethodGet, "/sea/sonel", GetSonelDataList)
	handle(http.MethodGet, "/sea/psmsl", GetPsmslDataList)
	handle(http.MethodGet, "/sea/ioc/{code}/history", IOCHistory)

	// WebSocket routes.
	handle(http.MethodGet, "/ws/global", GlobalWebsocket, upgradeWsMiddleware, validateWsMiddleware)
	handle(http.MethodGet, "/ws/data", DataWebsocket, upgradeWsMiddleware, validateWsMiddleware)

	// Auth routes.
	handle(http.MethodPost, "/auth/login", AuthLogin)
	handle(http.MethodPost, "/auth/register", Register)
	handle(http.MethodGet, "/auth/me", GetCurrentUser, authMW...)
	handle(http.MethodPut, "/auth/me", UpdateCurrentUser, authMW...)

	// Server-to-server compatibility routes (used by internal/upstreamauth & older relay servers).
	handle(http.MethodPost, loginPath, Login)
	handle(http.MethodGet, cameraLatestSnapshotPath, CameraLatestSnapShot, authMW...)

	// Station & Relay sync routes.
	handle(http.MethodPost, syncwire.StationPath, stationServer.ServeHTTP)
	handle(http.MethodGet, gnsssync.ManifestPath, gnssServer.ManifestHandler)
	handle(http.MethodPut, gnsssync.UploadPath, gnssServer.UploadHandler)
	handle(http.MethodGet, syncwire.RelayConfigPath, relayServer.ConfigHandler, authMW...)
	handle(http.MethodGet, syncwire.RelayFeedPath, relayServer.FeedHandler, authMW...)
	handle(http.MethodPost, syncwire.RelayBackfillPath, relayServer.BackfillHandler, authMW...)
	handle(http.MethodPost, syncPath, Sync, validateMiddleware) // Temporary legacy v1 relay compat.

	// Upstream routes.
	handle(http.MethodGet, "/upstreams", ListUpstreams, adminMW...)
	handle(http.MethodPost, "/upstreams", CreateUpstream, adminMW...)
	handle(http.MethodPut, "/upstreams/{id}", UpdateUpstream, adminMW...)
	handle(http.MethodDelete, "/upstreams/{id}", DeleteUpstream, adminMW...)

	// User & account application routes.
	handle(http.MethodGet, "/users", ListUsers, adminMW...)
	handle(http.MethodPost, "/users", CreateUser, adminMW...)
	handle(http.MethodPost, "/users/batch-delete", BatchDeleteUsers, adminMW...)
	handle(http.MethodPost, "/users/applications/approve", ApproveApplications, adminMW...)
	handle(http.MethodPut, "/users/{username}", UpdateUser, adminMW...)
	handle(http.MethodDelete, "/users/{username}", DeleteUser, adminMW...)

	// Permission routes.
	handle(http.MethodGet, "/permissions", ListPermissions, authMW...)
	handle(http.MethodPut, "/permissions/{username}", UpdatePermissions, adminMW...)
	handle(http.MethodGet, "/camera-permissions", ListCameraPermissions, authMW...)
	handle(http.MethodPut, "/camera-permissions/{username}", UpdateCameraPermissions, adminMW...)

	// Telemetry (history & status) routes.
	handle(http.MethodGet, "/data/history", DataHistory, authMW...)
	handle(http.MethodGet, "/status/events", ListStatusEvents, authMW...)
	handle(http.MethodGet, "/status/intervals", ListStatusIntervals, authMW...)

	// Station, device, item, and camera routes.
	handle(http.MethodGet, "/stations/public", ListPublicStations)
	handle(http.MethodGet, "/stations", ListStations, authMW...)
	handle(http.MethodPost, "/stations", CreateStation, adminMW...)
	handle(http.MethodPut, "/stations/{station_id}", UpdateStation, adminMW...)
	handle(http.MethodDelete, "/stations/{station_id}", DeleteStation, adminMW...)
	handle(http.MethodGet, "/stations/{station_id}/cameras/{name}/live-snapshot", CameraLiveSnapshot, validateMiddleware, validateLiveSnapshotMiddleware)
	handle(http.MethodGet, "/stations/{station_id}/cameras/{name}/snapshots", CameraLatestSnapshots, authMW...)

	handle(http.MethodGet, "/devices", ListDevices, authMW...)
	handle(http.MethodGet, "/device-records", ListDeviceRecords, authMW...)
	handle(http.MethodPost, "/device-records", CreateDeviceRecord, adminMW...)
	handle(http.MethodPut, "/device-records/{id}", UpdateDeviceRecord, adminMW...)
	handle(http.MethodGet, "/items", ListItems, authMW...)

	registerPprofRoutes(mux, adminMW...)

	return chain(mux, slogLoggerMiddleware, limitRequestBodyMiddleware)
}

const maxRequestBodyBytes = 1 << 20

func limitRequestBodyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 协议升级请求（/sync、/sync/station、WebSocket）不带请求体，连接会被 Hijack，不要包装；
		// GNSS 原始文件上传有独立的 max_file_mb 限流，不套用全局 1 MiB 上限。
		if r.Body != nil && r.Header.Get("Upgrade") == "" && r.URL.Path != gnsssync.UploadPath {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func registerPprofRoutes(mux *http.ServeMux, middlewares ...Middleware) {
	handle := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, chain(h, middlewares...))
	}
	handle("GET /debug/pprof/", pprof.Index)
	handle("GET /debug/pprof/cmdline", pprof.Cmdline)
	handle("GET /debug/pprof/profile", pprof.Profile)
	handle("GET /debug/pprof/symbol", pprof.Symbol)
	handle("GET /debug/pprof/trace", pprof.Trace)
}

func upgradeWsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, wsAcceptOptions)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()

		next.ServeHTTP(w, withWSConn(r, ws))
	})
}

var wsAcceptOptions = &websocket.AcceptOptions{
	InsecureSkipVerify: true,
}

type authResult struct {
	Request    *http.Request
	StatusCode int
}

func attachAuthenticatedUser(r *http.Request, username string) authResult {
	if username == "" {
		return authResult{StatusCode: http.StatusUnauthorized}
	}

	user, err := userManager.GetUser(username)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			return authResult{StatusCode: http.StatusUnauthorized}
		}
		slog.Error("Failed to get user info in request auth", "username", username, "error", err)
		return authResult{StatusCode: http.StatusInternalServerError}
	}
	if user.Role < auth.NormalUser {
		return authResult{StatusCode: http.StatusForbidden}
	}
	return authResult{Request: withRequestUser(r, username, user)}
}

func authenticateRequest(r *http.Request) authResult {
	username, err := userManager.GetLoginUser(r)
	if err != nil {
		return authResult{StatusCode: http.StatusInternalServerError}
	}
	return attachAuthenticatedUser(r, username)
}

func closeWSByHTTPStatus(ws *websocket.Conn, statusCode int) {
	wsCode := wsStatusInternalServerError
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		wsCode = wsStatusUnauthorized
	}
	_ = ws.Close(wsCode, http.StatusText(statusCode))
}

func validateWsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, ok := requestWSConn(r)
		if !ok {
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "websocket connection unavailable")
			return
		}

		authRes := authenticateRequest(r)
		if authRes.StatusCode != 0 {
			closeWSByHTTPStatus(ws, authRes.StatusCode)
			return
		}
		next.ServeHTTP(w, authRes.Request)
	})
}

func validateMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authRes := authenticateRequest(r)
		if authRes.StatusCode != 0 {
			switch authRes.StatusCode {
			case http.StatusUnauthorized:
				writeProblem(w, http.StatusUnauthorized, errCodeUnauthorized, "authentication required")
			case http.StatusForbidden:
				writeProblem(w, http.StatusForbidden, errCodeAccountDisabled, "account is disabled")
			default:
				writeProblem(w, authRes.StatusCode, errCodeInternal, "failed to verify authentication")
			}
			return
		}
		next.ServeHTTP(w, authRes.Request)
	})
}

func validateAdminMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requestRole(r) < auth.Admin {
			writeProblem(w, http.StatusForbidden, errCodeForbidden, "administrator privileges required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validateLiveSnapshotMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requestRole(r) < auth.Admin && !requestLiveCamera(r) {
			writeProblem(w, http.StatusForbidden, errCodeForbidden, "live camera permission required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func hijackUpgradeConn(w http.ResponseWriter) (net.Conn, error) {
	w.Header().Set("Upgrade", "websocket")
	w.Header().Set("Connection", "Upgrade")
	w.WriteHeader(http.StatusSwitchingProtocols)

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		slog.Error("Failed to hijack sync connection", "error", err)
		return nil, err
	}
	return conn, nil
}

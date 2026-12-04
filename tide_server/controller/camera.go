package controller

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"tide/internal/common"
	"tide/internal/custype"
	"tide/tide_server/auth"
	"tide/tide_server/db"
	"tide/tide_server/global"
	"tide/tide_server/syncstation"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
)

func ListCameraPermissions(w http.ResponseWriter, r *http.Request) {
	var username string
	role := requestRole(r)
	if role >= auth.Admin {
		username = r.URL.Query().Get("username")
	} else {
		username = requestUsername(r)
	}

	if role >= auth.Admin && username == "" {
		stations, err := db.GetStations()
		if err != nil {
			slog.Error("Failed to get stations for camera permissions", "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load camera permissions")
			return
		}
		permission := make(map[uuid.UUID][]string, len(stations))
		for _, item := range stations {
			var cams []string
			if len(item.Cameras) > 0 && string(item.Cameras) != "null" {
				_ = json.Unmarshal(item.Cameras, &cams)
			}
			permission[item.Id] = nonNilSlice(cams)
		}
		writeJSON(w, http.StatusOK, permission)
		return
	}

	permission, err := authorization.GetCameraStatusPermissions(username)
	if err != nil {
		slog.Error("Failed to get camera status permissions", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load camera permissions")
		return
	}
	writeJSON(w, http.StatusOK, nonNilMap(permission))
}

func UpdateCameraPermissions(w http.ResponseWriter, r *http.Request) {
	username := strings.ToLower(strings.TrimSpace(r.PathValue("username")))
	if username == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "username is required")
		return
	}
	var req struct {
		Scopes map[uuid.UUID][]string `json:"scopes"`
	}
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	if req.Scopes == nil {
		req.Scopes = map[uuid.UUID][]string{}
	}

	dstUser, err := userManager.GetUser(username)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "user not found")
			return
		}
		slog.Error("Failed to get user for camera permission edit", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load user")
		return
	}
	if dstUser.Role >= auth.Admin {
		writeProblem(w, http.StatusForbidden, errCodeForbidden, "cannot edit administrator camera permissions")
		return
	}
	if err = authorization.EditCameraStatusPermission(username, req.Scopes); err != nil {
		slog.Error("Failed to edit camera status permission", "username", username, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update camera permissions")
		return
	}
	writeJSON(w, http.StatusOK, req.Scopes)
}

// validCameraName 拒绝会改变路径含义的摄像头名。名字来自路径/查询参数，会被拼进快照缓存
// 目录的路径和发往上游的 URL。
func validCameraName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`) && !strings.ContainsRune(name, 0)
}

func CameraLiveSnapshot(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validCameraName(name) {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid camera name")
		return
	}
	rawStationID := r.PathValue("station_id")
	stationID, err := uuid.Parse(rawStationID)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}

	if b, snapErr := stationServer.RequestSnapshot(stationID, name, 30*time.Second); snapErr == nil {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(b)
		return
	} else if !errors.Is(snapErr, syncstation.ErrStationNotConnected) {
		slog.Warn("Live snapshot via station stream failed", "station_id", stationID, "camera", name, "error", snapErr)
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to capture live snapshot from station")
		return
	}

	value, ok := recvConnections.Load(stationID)
	if !ok {
		writeProblem(w, http.StatusServiceUnavailable, errCodeStationOffline, "station is offline")
		return
	}
	stationConn, err := value.(*yamux.Session).Open()
	if err != nil {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to open station snapshot stream")
		return
	}
	defer func() { _ = stationConn.Close() }()

	if _, err := stationConn.Write([]byte{common.MsgCameraSnapShot}); err != nil {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to request station snapshot")
		return
	}
	if err = json.NewEncoder(stationConn).Encode(name); err != nil {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to send camera name")
		return
	}
	// v1 协议没有错误帧：站点抓图失败时直接关流，一个字节都不会发。先读完再决定状态码，
	// 不能把空响应当成一张图片返回 200。快照大小与 v2 的帧上限一致。
	img, err := io.ReadAll(io.LimitReader(stationConn, maxLiveSnapshotBytes))
	if err != nil || len(img) == 0 {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "station returned empty snapshot")
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(img)
}

// maxLiveSnapshotBytes 是经 v1 连接转发的单张实时快照的上限。
const maxLiveSnapshotBytes = 32 << 20

type imgInfo struct {
	Millisecond custype.UnixMs `json:"millisecond"`
	Bytes       []byte         `json:"img"`
}

// CameraLatestSnapshots serves GET /stations/{station_id}/cameras/{name}/snapshots.
func CameraLatestSnapshots(w http.ResponseWriter, r *http.Request) {
	serveCameraLatestSnapshots(w, r, r.PathValue("station_id"), r.PathValue("name"), r.URL.Query().Get("after"))
}

// CameraLatestSnapShot serves the compatibility GET /cameraLatestSnapshot endpoint used by relay servers.
func CameraLatestSnapShot(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	serveCameraLatestSnapshots(w, r, q.Get("station_id"), q.Get("name"), q.Get("after"))
}

func serveCameraLatestSnapshots(w http.ResponseWriter, r *http.Request, stationIDRaw, cameraName, afterRaw string) {
	if !validCameraName(cameraName) || stationIDRaw == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id or camera name")
		return
	}
	stationID, err := uuid.Parse(stationIDRaw)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}
	var after int64
	if afterRaw != "" {
		parsed, err := strconv.ParseInt(afterRaw, 10, 64)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid after timestamp")
			return
		}
		after = parsed
	}

	if requestRole(r) < auth.Admin {
		if !authorization.CheckCameraStatusPermission(requestUsername(r), stationID, cameraName) {
			writeProblem(w, http.StatusForbidden, errCodeForbidden, "no permission to access this camera")
			return
		}
	}

	isUp, err := db.IsUpstreamStation(stationID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "station not found")
		} else {
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load station")
		}
		return
	}

	// The station is from upstream.
	if isUp {
		responded := false
		defer func() {
			if !responded {
				writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to fetch snapshots from upstream")
			}
		}()

		var latestCacheTS custype.UnixMs
		cachedDirs, err := os.ReadDir(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName))
		if err != nil {
			slog.Error("Failed to read cached dirs", "error", err)
			if !errors.Is(err, fs.ErrNotExist) {
				return
			}
			if err = os.MkdirAll(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName), 0755); err != nil {
				slog.Error("Failed to create cached dirs", "error", err)
				return
			}
		} else if len(cachedDirs) > 0 {
			name := cachedDirs[len(cachedDirs)-1].Name()
			if len(name) != 17 {
				return
			}
			ts, err := strconv.ParseInt(name[:13], 10, 64)
			if err != nil {
				slog.Error("Failed to parse timestamp", "error", err)
				return
			}
			latestCacheTS = custype.UnixMs(ts)
		}

		ups, err := db.GetUpstreamsByStationId(stationID)
		if err != nil {
			slog.Error("Failed to get upstreams", "error", err)
			return
		}
		for _, upstream := range ups {
			value, ok := recvConnections.Load(upstream.Id)
			if !ok {
				continue
			}
			upstreamState := value.(*upstreamSyncState)
			if upstreamState.httpClient == nil {
				slog.Error("Upstream auth client unavailable", "upstream_id", upstream.Id, "url", upstreamState.config.Url)
				continue
			}
			snapshotURL := upstreamState.config.Url + cameraLatestSnapshotPath + "?station_id=" + stationID.String() + "&name=" + url.QueryEscape(cameraName) + "&after=" + latestCacheTS.String()
			resp, err := upstreamState.httpClient.DoWithAuth(r.Context(), func(token string) (*http.Request, error) {
				req, reqErr := http.NewRequestWithContext(r.Context(), http.MethodGet, snapshotURL, nil)
				if reqErr != nil {
					return nil, reqErr
				}
				addAuthorization(req, token)
				return req, nil
			})
			if err != nil {
				slog.Error("Failed to get upstream snapshot", "error", err)
				continue
			}
			if resp.StatusCode != http.StatusOK {
				_ = resp.Body.Close()
				return
			}
			var imgsFromUp []imgInfo
			err = json.NewDecoder(resp.Body).Decode(&imgsFromUp)
			_ = resp.Body.Close()
			if err != nil {
				slog.Error("Failed to decode upstream snapshot", "error", err)
				return
			}
			for _, img := range imgsFromUp {
				err = os.WriteFile(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName, img.Millisecond.String()+".jpg"), img.Bytes, 0755)
				if err != nil {
					slog.Error("Failed to write upstream snapshot", "error", err)
					return
				}
			}
			i := len(cachedDirs) + len(imgsFromUp) - global.Config.Tide.Camera.LatestSnapshotCount
			for _, dir := range cachedDirs {
				if i > 0 {
					i--
					_ = os.Remove(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName, dir.Name()))
				}
			}

			var imgsReturn []imgInfo
			for _, img := range imgsFromUp {
				if int64(img.Millisecond) > after && len(imgsReturn) <= global.Config.Tide.Camera.LatestSnapshotCount {
					imgsReturn = append(imgsReturn, img)
				} else {
					goto WriteResponse
				}
			}
			for _, cachedDir := range slices.Backward(cachedDirs) {
				name := cachedDir.Name()
				if len(name) != 17 {
					return
				}
				ts, err := strconv.ParseInt(name[:13], 10, 64)
				if err != nil {
					slog.Error("Failed to parse timestamp", "error", err)
					return
				}
				if ts > after && len(imgsReturn) < global.Config.Tide.Camera.LatestSnapshotCount {
					all, err := os.ReadFile(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName, name))
					if err != nil {
						slog.Error("Failed to read cached snapshot", "error", err)
						return
					}
					imgsReturn = append(imgsReturn, imgInfo{Millisecond: custype.UnixMs(ts), Bytes: all})
				} else {
					goto WriteResponse
				}
			}
		WriteResponse:
			responded = true
			writeJSON(w, http.StatusOK, nonNilSlice(imgsReturn))
			break
		}
		return
	}

	// The station is local.
	imgs, err := readLocalStationImgs(stationID, cameraName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSON(w, http.StatusOK, []imgInfo{})
			return
		}
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to read local snapshots")
		return
	}
	start := 0
	if len(imgs) > global.Config.Tide.Camera.LatestSnapshotCount {
		start = len(imgs) - global.Config.Tide.Camera.LatestSnapshotCount
	}
	imgs = imgs[start:]

	imgsReturn := make([]imgInfo, 0, len(imgs))
	for _, img := range slices.Backward(imgs) {
		file, err := os.Open(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName, img))
		if err != nil {
			slog.Error("Failed to open local snapshot", "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to read local snapshot")
			return
		}
		info, err := file.Stat()
		_ = file.Close()
		if err != nil {
			slog.Error("Failed to stat local snapshot", "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to read local snapshot")
			return
		}
		if info.ModTime().UnixMilli() <= after {
			break
		}
		all, err := os.ReadFile(path.Join(global.Config.Tide.Camera.Storage, stationID.String(), cameraName, img))
		if err != nil {
			slog.Error("Failed to read local snapshot", "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to read local snapshot")
			return
		}
		imgsReturn = append(imgsReturn, imgInfo{Millisecond: custype.ToUnixMs(info.ModTime()), Bytes: all})
	}
	writeJSON(w, http.StatusOK, imgsReturn)
}

func readLocalStationImgs(stationId uuid.UUID, cameraName string) ([]string, error) {
	var imgs []string

	err := fs.WalkDir(os.DirFS(path.Join(global.Config.Tide.Camera.Storage, stationId.String(), cameraName)), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "dav" {
				return fs.SkipDir
			}
		} else if path.Ext(d.Name()) == ".jpg" {
			imgs = append(imgs, p)
		}
		return nil
	})
	return imgs, err
}

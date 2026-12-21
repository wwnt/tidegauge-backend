package relay

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"
	"tide/tide_server/auth"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

const (
	defaultFeedLimit         = 1000
	defaultBackfillDataLimit = 5000
	maxFeedLimit             = 5000
	maxBackfillTargets       = 2000
	maxBackfillRequestBytes  = 1 << 20
	defaultFeedWaitSec       = 30
	maxFeedWaitSec           = 60
)

// ConfigItem carries pure item configuration metadata (no live status) for GET /relay/config.
type ConfigItem struct {
	StationId  uuid.UUID `json:"station_id"`
	Name       string    `json:"name"`
	Type       string    `json:"type"`
	DeviceName string    `json:"device_name"`
}

// ConfigStation carries pure station configuration metadata (no live status) for GET /relay/config.
type ConfigStation struct {
	Id         uuid.UUID       `json:"id"`
	Identifier string          `json:"identifier"`
	Name       string          `json:"name"`
	Location   json.RawMessage `json:"location,omitempty"`
	Cameras    json.RawMessage `json:"cameras,omitempty"`
	Devices    []db.Device     `json:"devices,omitempty"`
	Items      []ConfigItem    `json:"items,omitempty"`
}

// ConfigSnapshot is returned by GET /relay/config.
// It carries only configuration metadata and sequence watermarks; runtime status transitions flow
// exclusively through GET /relay/feed.
type ConfigSnapshot struct {
	LogID           uuid.UUID             `json:"log_id"`
	ConfigVersion   int64                 `json:"config_version"`
	LatestDataSeq   int64                 `json:"latest_data_seq"`
	LatestStatusSeq int64                 `json:"latest_status_seq"`
	Stations        []ConfigStation       `json:"stations"`
	DeviceRecords   []db.DeviceRecord     `json:"device_records"`
	Available       common.UUIDStringsMap `json:"available"`
}

// AuthDeps abstracts user/permission lookup for relay handlers.
type AuthDeps struct {
	Permission          auth.Permission
	UsernameFromRequest func(*http.Request) string
	RoleFromRequest     func(*http.Request) int
}

// Server serves GET /relay/config and GET /relay/feed for downstream relay servers.
type Server struct {
	Auth         AuthDeps
	Notifier     *FeedNotifier
	DataDelaySec func() time.Duration
	Logger       *slog.Logger
}

// ConfigHandler handles GET /relay/config.
func (s *Server) ConfigHandler(w http.ResponseWriter, r *http.Request) {
	if s.Auth.UsernameFromRequest == nil || s.Auth.RoleFromRequest == nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	username := s.Auth.UsernameFromRequest(r)
	role := s.Auth.RoleFromRequest(r)
	isAdmin := role >= auth.Admin

	var dataDelay time.Duration
	if s.DataDelaySec != nil {
		dataDelay = s.DataDelaySec()
	}

	syncState, latestDataSeq, latestStatusSeq, err := db.GetSyncStateAndLatestSeqs(dataDelay)
	if err != nil {
		s.log().Error("relay config: get sync_state and latest feed seqs failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	stationsFull, err := db.GetStationsFullInfo()
	if err != nil {
		s.log().Error("relay config: get stations full info failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	deviceRecords, err := db.GetDeviceRecords()
	if err != nil {
		s.log().Error("relay config: get device records failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	localAvail, err := db.GetAvailableItems()
	if err != nil {
		s.log().Error("relay config: get available items failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	var permitted map[uuid.UUID]map[string]struct{}
	if !isAdmin {
		if s.Auth.Permission == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rawPerms, err := s.Auth.Permission.GetPermissions(username)
		if err != nil {
			s.log().Error("relay config: get permissions failed", "username", username, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		permitted = make(map[uuid.UUID]map[string]struct{}, len(rawPerms))
		for stationID, items := range rawPerms {
			if len(items) == 0 {
				continue
			}
			set := make(map[string]struct{}, len(items))
			for _, name := range items {
				set[name] = struct{}{}
			}
			permitted[stationID] = set
		}

		filteredRecords := make([]db.DeviceRecord, 0, len(deviceRecords))
		for _, dr := range deviceRecords {
			if len(permitted[dr.StationId]) > 0 {
				filteredRecords = append(filteredRecords, dr)
			}
		}
		deviceRecords = filteredRecords
	}

	configStations := make([]ConfigStation, 0, len(stationsFull))
	for _, st := range stationsFull {
		var allowedItems map[string]struct{}
		if !isAdmin {
			allowedItems = permitted[st.Id]
			if len(allowedItems) == 0 {
				continue
			}
		}
		cfgItems := make([]ConfigItem, 0, len(st.Items))
		for _, it := range st.Items {
			if !isAdmin {
				if _, ok := allowedItems[it.Name]; !ok {
					continue
				}
			}
			cfgItems = append(cfgItems, ConfigItem{
				StationId:  it.StationId,
				Name:       it.Name,
				Type:       it.Type,
				DeviceName: it.DeviceName,
			})
		}
		configStations = append(configStations, ConfigStation{
			Id:         st.Id,
			Identifier: st.Identifier,
			Name:       st.Name,
			Location:   st.Location,
			Cameras:    st.Cameras,
			Devices:    st.Devices,
			Items:      cfgItems,
		})
	}

	avail := make(common.UUIDStringsMap)
	for _, si := range localAvail {
		if !isAdmin {
			if _, ok := permitted[si.StationId][si.ItemName]; !ok {
				continue
			}
		}
		avail[si.StationId] = append(avail[si.StationId], si.ItemName)
	}

	snap := ConfigSnapshot{
		LogID:           syncState.LogID,
		ConfigVersion:   syncState.ConfigVersion,
		LatestDataSeq:   latestDataSeq,
		LatestStatusSeq: latestStatusSeq,
		Stations:        configStations,
		DeviceRecords:   deviceRecords,
		Available:       avail,
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snap)
}

// FeedHandler handles GET /relay/feed?data_after=D&status_after=S&cfg_ver=V&wait=30&limit=1000.
func (s *Server) FeedHandler(w http.ResponseWriter, r *http.Request) {
	if s.Auth.UsernameFromRequest == nil || s.Auth.RoleFromRequest == nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	username := s.Auth.UsernameFromRequest(r)
	isAdmin := s.Auth.RoleFromRequest(r) >= auth.Admin

	q := r.URL.Query()
	dataAfter, err := parseOptionalInt64(q.Get("data_after"), 0)
	if err != nil || dataAfter < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	statusAfter, err := parseOptionalInt64(q.Get("status_after"), 0)
	if err != nil || statusAfter < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	clientCfgVer, err := parseOptionalInt64(q.Get("cfg_ver"), 0)
	if err != nil || clientCfgVer < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	waitSec, err := parseOptionalInt64(q.Get("wait"), defaultFeedWaitSec)
	if err != nil || waitSec < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if waitSec > maxFeedWaitSec {
		waitSec = maxFeedWaitSec
	}
	limit64, err := parseOptionalInt64(q.Get("limit"), defaultFeedLimit)
	if err != nil || limit64 <= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if limit64 > maxFeedLimit {
		limit64 = maxFeedLimit
	}

	var dataDelay time.Duration
	if s.DataDelaySec != nil {
		dataDelay = s.DataDelaySec()
	}

	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)

	for {
		var waitCh <-chan struct{}
		if s.Notifier != nil {
			waitCh = s.Notifier.WaitChan()
		}

		page, err := db.QueryRelayFeed(
			username, isAdmin, dataAfter, statusAfter, int(limit64), dataDelay,
		)
		if err != nil {
			s.log().Error("relay feed: query feed failed", "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		hasPayload := len(page.Columns) > 0 || len(page.StatusEvents) > 0 || page.NextDataSeq > dataAfter || page.NextStatusSeq > statusAfter
		cfgChanged := clientCfgVer > 0 && page.SyncState.ConfigVersion != clientCfgVer

		if hasPayload || cfgChanged || waitSec == 0 || time.Now().After(deadline) {
			encoded, err := syncwire.EncodeRelayFeed(syncwire.RelayFeed{
				LogID:         page.SyncState.LogID,
				ConfigVersion: page.SyncState.ConfigVersion,
				NextDataSeq:   page.NextDataSeq,
				NextStatusSeq: page.NextStatusSeq,
				DataHasMore:   page.DataHasMore,
				StatusHasMore: page.StatusHasMore,
				Columns:       page.Columns,
				StatusEvents:  page.StatusEvents,
			})
			if err != nil {
				s.log().Error("relay feed: encode response failed", "error", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(encoded)
			return
		}

		remaining := time.Until(deadline)
		if remaining <= 0 || waitCh == nil {
			waitSec = 0
			continue
		}
		timer := time.NewTimer(remaining)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-waitCh:
			timer.Stop()
		case <-timer.C:
			waitSec = 0
		}
	}
}

// BackfillHandler handles POST /relay/backfill for stateless, index-backed historical backfill
// of newly visible station/item targets.
func (s *Server) BackfillHandler(w http.ResponseWriter, r *http.Request) {
	if s.Auth.UsernameFromRequest == nil || s.Auth.RoleFromRequest == nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	username := s.Auth.UsernameFromRequest(r)
	isAdmin := s.Auth.RoleFromRequest(r) >= auth.Admin

	var req syncwire.RelayBackfillRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBackfillRequestBytes)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.Kind != syncwire.BackfillKindStatus && req.Kind != syncwire.BackfillKindData {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if len(req.Targets) > maxBackfillTargets || req.Limit < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	limit := req.Limit
	if limit == 0 {
		if req.Kind == syncwire.BackfillKindData {
			limit = defaultBackfillDataLimit
		} else {
			limit = defaultFeedLimit
		}
	}
	if limit > maxFeedLimit {
		limit = maxFeedLimit
	}

	var dataDelay time.Duration
	if s.DataDelaySec != nil {
		dataDelay = s.DataDelaySec()
	}

	page, err := db.QueryRelayBackfill(username, isAdmin, req, limit, dataDelay)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrBackfillForbidden):
			w.WriteHeader(http.StatusForbidden)
		case errors.Is(err, db.ErrInvalidBackfillKind):
			w.WriteHeader(http.StatusBadRequest)
		default:
			s.log().Error("relay backfill: query failed", "kind", req.Kind, "targets", len(req.Targets), "error", err)
			w.WriteHeader(http.StatusInternalServerError)
		}
		return
	}

	encoded, err := syncwire.EncodeRelayBackfill(page)
	if err != nil {
		s.log().Error("relay backfill: encode response failed", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(encoded)
}

func parseOptionalInt64(raw string, def int64) (int64, error) {
	if raw == "" {
		return def, nil
	}
	return strconv.ParseInt(raw, 10, 64)
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

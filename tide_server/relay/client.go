package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"
	"tide/internal/upstreamauth"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

const (
	configRequestTimeout = 30 * time.Second
	feedRequestGrace     = 30 * time.Second
)

// ErrRelayUnsupported indicates that the upstream server returned 404 for GET /relay/config
// (e.g., an older upstream still running legacy v1 sync only).
var ErrRelayUnsupported = errors.New("upstream does not support HTTP relay")

// IngestHints classifies whether an ingested feed page is historical catch-up or live streaming.
type IngestHints struct {
	DataBackfill   bool
	StatusBackfill bool
}

// DownstreamNotifier propagates relayed updates to local WebSocket subscribers,
// downstream HTTP relay waiters, and legacy v1 subscribers.
type DownstreamNotifier interface {
	OnConfigChanged(available common.UUIDStringsMap)
	OnIngest(res db.IngestResult, identifiers map[uuid.UUID]string, hints IngestHints)
	OnStatusCatchupDone(applied []db.InsertedStatusEvent, identifiers map[uuid.UUID]string)
}

type statusTargetKey struct {
	stationID uuid.UUID
	itemName  string
}

func sortedStatusEvents(m map[statusTargetKey]db.InsertedStatusEvent) []db.InsertedStatusEvent {
	if len(m) == 0 {
		return nil
	}
	keys := make([]statusTargetKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if a, b := keys[i].stationID.String(), keys[j].stationID.String(); a != b {
			return a < b
		}
		return keys[i].itemName < keys[j].itemName
	})
	out := make([]db.InsertedStatusEvent, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}

// DownstreamConfig identifies one upstream relay link and its HTTP auth client.
type DownstreamConfig struct {
	UpstreamID       int
	BaseURL          string
	AuthClient       *upstreamauth.Client
	EditLock         *sync.Mutex
	Notifier         DownstreamNotifier
	FeedLimit        int
	FeedWaitSec      int
	BackfillFromZero bool
	Logger           *slog.Logger
}

func (cfg DownstreamConfig) log() *slog.Logger {
	if cfg.Logger != nil {
		return cfg.Logger
	}
	return slog.Default()
}

// RunDownstreamSync runs one full HTTP relay lifecycle (config snapshot + feed long-polling)
// until ctx cancels, an unrecoverable error occurs, or ErrRelayUnsupported is returned.
func RunDownstreamSync(ctx context.Context, cfg DownstreamConfig) error {
	if cfg.AuthClient == nil {
		return errors.New("relay downstream: nil auth client")
	}
	configURL, err := syncwire.RelayConfigURL(cfg.BaseURL)
	if err != nil {
		return err
	}
	feedURL, err := syncwire.RelayFeedURL(cfg.BaseURL)
	if err != nil {
		return err
	}
	limit := cfg.FeedLimit
	if limit <= 0 {
		limit = defaultFeedLimit
	}
	waitSec := cfg.FeedWaitSec
	if waitSec <= 0 {
		waitSec = defaultFeedWaitSec
	}

	snap, err := fetchConfigSnapshot(ctx, cfg.AuthClient, configURL)
	if err != nil {
		return err
	}
	identifiers, err := applyConfigSnapshot(cfg, snap)
	if err != nil {
		return err
	}

	dataCursor, statusCursor, err := reconcileUpstreamCursor(cfg, snap)
	if err != nil {
		return err
	}
	activeLogID := snap.LogID
	cfgVer := snap.ConfigVersion
	dataCatchingUp := dataCursor < snap.LatestDataSeq
	statusCatchingUp := statusCursor < snap.LatestStatusSeq
	statusCatchupHadEvents := false
	pendingStatuses := make(map[statusTargetKey]db.InsertedStatusEvent)

	cfg.log().Info("Upstream HTTP relay connected",
		"upstream_id", cfg.UpstreamID,
		"url", cfg.BaseURL,
		"log_id", activeLogID,
		"config_version", cfgVer,
		"stations", len(snap.Stations),
		"data_cursor", dataCursor,
		"status_cursor", statusCursor,
		"data_catching_up", dataCatchingUp,
		"status_catching_up", statusCatchingUp,
	)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		q := url.Values{}
		q.Set("data_after", strconv.FormatInt(dataCursor, 10))
		q.Set("status_after", strconv.FormatInt(statusCursor, 10))
		q.Set("cfg_ver", strconv.FormatInt(cfgVer, 10))
		q.Set("wait", strconv.Itoa(waitSec))
		q.Set("limit", strconv.Itoa(limit))

		feed, err := fetchFeed(ctx, cfg.AuthClient, feedURL+"?"+q.Encode(), waitSec)
		if err != nil {
			return err
		}

		if feed.LogID != activeLogID {
			cfg.log().Warn("Upstream relay log_id changed, resetting cursor",
				"upstream_id", cfg.UpstreamID, "old_log_id", activeLogID, "new_log_id", feed.LogID)
			snap, err = fetchConfigSnapshot(ctx, cfg.AuthClient, configURL)
			if err != nil {
				return err
			}
			identifiers, err = applyConfigSnapshot(cfg, snap)
			if err != nil {
				return err
			}
			activeLogID = snap.LogID
			cfgVer = snap.ConfigVersion
			dataCursor = 0
			statusCursor = 0
			dataCatchingUp = snap.LatestDataSeq > 0
			statusCatchingUp = snap.LatestStatusSeq > 0
			statusCatchupHadEvents = false
			clear(pendingStatuses)
			if err = db.SetUpstreamCursor(cfg.UpstreamID, activeLogID, dataCursor, statusCursor); err != nil {
				return err
			}
			continue
		}

		isDataBackfill := dataCatchingUp || feed.DataHasMore
		isStatusBackfill := statusCatchingUp || feed.StatusHasMore

		points := make([]db.IngestPoint, 0)
		for _, col := range feed.Columns {
			for i, ts := range col.Timestamps {
				points = append(points, db.IngestPoint{
					StationID:  col.StationID,
					ItemName:   col.ItemName,
					RecordedAt: time.UnixMilli(ts),
					Value:      col.Values[i],
				})
			}
		}

		events := make([]db.IngestStatusEvent, 0, len(feed.StatusEvents))
		for _, ev := range feed.StatusEvents {
			events = append(events, db.IngestStatusEvent{
				StationID: ev.StationID,
				ItemName:  ev.ItemName,
				ChangedAt: time.UnixMilli(ev.ChangedAt),
				Status:    ev.Status,
				Detail:    ev.Detail,
			})
		}

		if len(points) > 0 || len(events) > 0 || feed.NextDataSeq != dataCursor || feed.NextStatusSeq != statusCursor {
			res, err := db.Ingest(points, events, nil, &db.UpstreamCursorUpdate{
				UpstreamID:   cfg.UpstreamID,
				LogID:        activeLogID,
				DataCursor:   feed.NextDataSeq,
				StatusCursor: feed.NextStatusSeq,
			})
			if err != nil {
				return err
			}
			dataCursor = feed.NextDataSeq
			statusCursor = feed.NextStatusSeq
			if isStatusBackfill {
				if len(res.StatusEvents) > 0 || len(res.AppliedStatuses) > 0 {
					statusCatchupHadEvents = true
				}
				for _, ev := range res.AppliedStatuses {
					pendingStatuses[statusTargetKey{stationID: ev.StationID, itemName: ev.ItemName}] = ev
				}
			}
			if cfg.Notifier != nil {
				cfg.Notifier.OnIngest(res, identifiers, IngestHints{
					DataBackfill:   isDataBackfill,
					StatusBackfill: isStatusBackfill,
				})
			}
		}

		dataCatchingUp = feed.DataHasMore
		statusCatchingUp = feed.StatusHasMore
		if isStatusBackfill && !statusCatchingUp {
			if statusCatchupHadEvents && cfg.Notifier != nil {
				cfg.Notifier.OnStatusCatchupDone(sortedStatusEvents(pendingStatuses), identifiers)
			}
			statusCatchupHadEvents = false
			clear(pendingStatuses)
		}

		if feed.ConfigVersion != cfgVer {
			cfg.log().Info("Upstream config_version changed, refreshing snapshot",
				"upstream_id", cfg.UpstreamID, "old_cfg_ver", cfgVer, "new_cfg_ver", feed.ConfigVersion)
			snap, err = fetchConfigSnapshot(ctx, cfg.AuthClient, configURL)
			if err != nil {
				return err
			}
			identifiers, err = applyConfigSnapshot(cfg, snap)
			if err != nil {
				return err
			}
			if snap.LogID != activeLogID {
				cfg.log().Warn("Upstream log_id changed during config refresh, resetting cursor",
					"upstream_id", cfg.UpstreamID, "old_log_id", activeLogID, "new_log_id", snap.LogID)
				activeLogID = snap.LogID
				dataCursor = 0
				statusCursor = 0
				dataCatchingUp = snap.LatestDataSeq > 0
				statusCatchingUp = snap.LatestStatusSeq > 0
				statusCatchupHadEvents = false
				clear(pendingStatuses)
				if err = db.SetUpstreamCursor(cfg.UpstreamID, activeLogID, dataCursor, statusCursor); err != nil {
					return err
				}
			}
			cfgVer = snap.ConfigVersion
		}
	}
}

func fetchConfigSnapshot(ctx context.Context, client *upstreamauth.Client, url string) (ConfigSnapshot, error) {
	reqCtx, cancel := context.WithTimeout(ctx, configRequestTimeout)
	defer cancel()

	resp, err := client.DoWithAuth(reqCtx, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, nil
	})
	if err != nil {
		return ConfigSnapshot{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return ConfigSnapshot{}, ErrRelayUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		return ConfigSnapshot{}, fmt.Errorf("relay config HTTP %d", resp.StatusCode)
	}
	var snap ConfigSnapshot
	if err := json.NewDecoder(io.LimitReader(resp.Body, syncwire.DefaultMaxFrameBytes)).Decode(&snap); err != nil {
		return ConfigSnapshot{}, err
	}
	return snap, nil
}

func fetchFeed(ctx context.Context, client *upstreamauth.Client, url string, waitSec int) (syncwire.RelayFeed, error) {
	if waitSec < 0 {
		waitSec = 0
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(waitSec)*time.Second+feedRequestGrace)
	defer cancel()

	resp, err := client.DoWithAuth(reqCtx, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, nil
	})
	if err != nil {
		return syncwire.RelayFeed{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return syncwire.RelayFeed{}, fmt.Errorf("relay feed HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, syncwire.DefaultMaxFrameBytes))
	if err != nil {
		return syncwire.RelayFeed{}, err
	}
	return syncwire.DecodeRelayFeed(raw)
}

func reconcileUpstreamCursor(cfg DownstreamConfig, snap ConfigSnapshot) (dataCursor, statusCursor int64, err error) {
	storedLogID, hasLogID, dCursor, sCursor, err := db.GetUpstreamCursor(cfg.UpstreamID)
	if err != nil {
		return 0, 0, err
	}
	if !hasLogID {
		if !cfg.BackfillFromZero {
			dCursor = snap.LatestDataSeq
		}
		// Always start status_cursor at 0 so a brand-new downstream reconstructs current
		// station/item statuses and status history purely from the ordered /relay/feed stream.
		sCursor = 0
		if err = db.SetUpstreamCursor(cfg.UpstreamID, snap.LogID, dCursor, sCursor); err != nil {
			return 0, 0, err
		}
		cfg.log().Info("Initialized upstream relay cursors",
			"upstream_id", cfg.UpstreamID,
			"log_id", snap.LogID,
			"data_cursor", dCursor,
			"status_cursor", sCursor,
			"backfill_from_zero", cfg.BackfillFromZero,
		)
		return dCursor, sCursor, nil
	}
	if storedLogID != snap.LogID {
		cfg.log().Warn("Upstream log_id changed on connect, resetting relay cursors to 0",
			"upstream_id", cfg.UpstreamID,
			"old_log_id", storedLogID,
			"new_log_id", snap.LogID,
		)
		if err = db.SetUpstreamCursor(cfg.UpstreamID, snap.LogID, 0, 0); err != nil {
			return 0, 0, err
		}
		return 0, 0, nil
	}
	return dCursor, sCursor, nil
}

type stationDiff struct {
	oldDevices []db.Device
	oldItems   []db.Item
	newDevices map[string]struct{}
	newItems   map[string]struct{}
}

func applyConfigSnapshot(cfg DownstreamConfig, snap ConfigSnapshot) (map[uuid.UUID]string, error) {
	if cfg.EditLock != nil {
		cfg.EditLock.Lock()
		defer cfg.EditLock.Unlock()
	}

	configChanged := false
	identifiers := make(map[uuid.UUID]string, len(snap.Stations))
	oldStations, err := db.GetStationsByUpstreamId(cfg.UpstreamID)
	if err != nil {
		return nil, err
	}

	newStationIDs := make(map[uuid.UUID]struct{}, len(snap.Stations))
	diffs := make(map[uuid.UUID]stationDiff, len(snap.Stations))

	for _, stCfg := range snap.Stations {
		newStationIDs[stCfg.Id] = struct{}{}
		identifiers[stCfg.Id] = stCfg.Identifier

		oldDevices, err := db.GetDevices(stCfg.Id)
		if err != nil {
			return nil, err
		}
		oldItems, err := db.GetItems(stCfg.Id)
		if err != nil {
			return nil, err
		}

		if n, err := db.SyncStation(cfg.UpstreamID, db.Station{
			Id:         stCfg.Id,
			Identifier: stCfg.Identifier,
			Name:       stCfg.Name,
			Location:   stCfg.Location,
		}); err != nil {
			return nil, err
		} else if n > 0 {
			configChanged = true
		}
		if n, err := db.SyncStationCannotEdit(stCfg.Id, stCfg.Cameras); err != nil {
			return nil, err
		} else if n > 0 {
			configChanged = true
		}

		newDevices := make(map[string]struct{}, len(stCfg.Devices))
		for _, d := range stCfg.Devices {
			newDevices[d.Name] = struct{}{}
			if n, err := db.SyncDevice(d); err != nil {
				return nil, err
			} else if n > 0 {
				configChanged = true
			}
		}

		newItems := make(map[string]struct{}, len(stCfg.Items))
		for _, it := range stCfg.Items {
			newItems[it.Name] = struct{}{}
			if n, err := db.SyncItem(db.Item{
				StationId:  it.StationId,
				Name:       it.Name,
				Type:       it.Type,
				DeviceName: it.DeviceName,
			}); err != nil {
				return nil, err
			} else if n > 0 {
				configChanged = true
			}
		}

		diffs[stCfg.Id] = stationDiff{
			oldDevices: oldDevices,
			oldItems:   oldItems,
			newDevices: newDevices,
			newItems:   newItems,
		}
	}

	availChanged, err := db.UpdateAvailableItems(cfg.UpstreamID, snap.Available)
	if err != nil {
		return nil, err
	}
	if availChanged > 0 {
		configChanged = true
	}

	// Soft-delete obsolete items only if no other upstream still supplies them, then prune obsolete devices.
	for stationID, d := range diffs {
		up, upErr := db.IsUpstreamStation(stationID)
		if upErr != nil || !up {
			continue
		}
		for _, oldI := range d.oldItems {
			if _, ok := d.newItems[oldI.Name]; !ok {
				res, err := db.TideDB.Exec(
					`update items set deleted_at = now(), device_name = null
					  where station_id = $1 and name = $2 and available = '' and deleted_at is null`,
					oldI.StationId, oldI.Name,
				)
				if err != nil {
					return nil, err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					configChanged = true
				}
			}
		}
		for _, oldD := range d.oldDevices {
			if _, ok := d.newDevices[oldD.Name]; !ok {
				var stillReferenced bool
				if err = db.TideDB.QueryRow(
					`select exists(select 1 from items where station_id=$1 and device_name=$2 and deleted_at is null)`,
					oldD.StationId, oldD.Name,
				).Scan(&stillReferenced); err != nil {
					return nil, err
				}
				if !stillReferenced {
					if n, err := db.DelDevice(oldD.StationId, oldD.Name); err != nil {
						return nil, err
					} else if n > 0 {
						configChanged = true
					}
				}
			}
		}
	}

	for _, oldS := range oldStations {
		if _, ok := newStationIDs[oldS.Id]; !ok {
			if n, err := db.DelUpstreamStation(cfg.UpstreamID, oldS.Id); err != nil {
				return nil, err
			} else if n > 0 {
				configChanged = true
			}
		}
	}

	for _, dr := range snap.DeviceRecords {
		if n, err := db.SyncDeviceRecord(dr); err != nil {
			return nil, err
		} else if n > 0 {
			configChanged = true
		}
	}

	if configChanged {
		if _, err = db.BumpConfigVersion(); err != nil {
			return nil, err
		}
	}
	if cfg.Notifier != nil {
		if availChanged > 0 {
			cfg.Notifier.OnConfigChanged(snap.Available)
		} else if configChanged {
			cfg.Notifier.OnConfigChanged(nil)
		}
	}
	return identifiers, nil
}

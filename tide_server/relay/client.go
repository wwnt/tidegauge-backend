package relay

import (
	"bytes"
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
	configRequestTimeout      = 30 * time.Second
	feedRequestGrace          = 30 * time.Second
	backfillRequestTimeout    = 60 * time.Second
	maxBackfillRefreshRetries = 5
)

// ErrRelayUnsupported indicates that the upstream server returned 404 for GET /relay/config
// (e.g., an older upstream still running legacy v1 sync only).
var ErrRelayUnsupported = errors.New("upstream does not support HTTP relay")

var (
	errBackfillForbidden    = errors.New("relay backfill target forbidden")
	errBackfillLogIDChanged = errors.New("relay backfill upstream log_id changed")
)

// IngestHints classifies whether an ingested feed or backfill page is historical catch-up or live streaming.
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
	UpstreamID        int
	BaseURL           string
	AuthClient        *upstreamauth.Client
	EditLock          *sync.Mutex
	Notifier          DownstreamNotifier
	OnConnected       func()
	FeedLimit         int
	BackfillDataLimit int
	FeedWaitSec       int
	BackfillFromZero  bool
	Logger            *slog.Logger
}

func (cfg DownstreamConfig) log() *slog.Logger {
	if cfg.Logger != nil {
		return cfg.Logger
	}
	return slog.Default()
}

type downstreamSession struct {
	cfg         DownstreamConfig
	configURL   string
	feedURL     string
	backfillURL string
	feedLimit   int
	dataLimit   int
	waitSec     int

	activeLogID  uuid.UUID
	cfgVer       int64
	dataCursor   int64
	statusCursor int64
	identifiers  map[uuid.UUID]string
	gpioItems    map[db.UpstreamScopeTarget]struct{}

	dataCatchingUp         bool
	statusCatchingUp       bool
	statusCatchupHadEvents bool
	pendingFeedStatuses    map[statusTargetKey]db.InsertedStatusEvent

	pendingData    []db.UpstreamScopeTarget
	dataHasAfter   bool
	dataAfterMicro int64
}

// RunDownstreamSync runs one full HTTP relay lifecycle (config snapshot, scoped status/data
// backfill, and steady-state feed long-polling) until ctx cancels, an unrecoverable error occurs,
// or ErrRelayUnsupported is returned.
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
	backfillURL, err := syncwire.RelayBackfillURL(cfg.BaseURL)
	if err != nil {
		return err
	}

	feedLimit := cfg.FeedLimit
	if feedLimit <= 0 {
		feedLimit = defaultFeedLimit
	}
	dataLimit := cfg.BackfillDataLimit
	if dataLimit <= 0 {
		dataLimit = defaultBackfillDataLimit
	}
	waitSec := cfg.FeedWaitSec
	if waitSec <= 0 {
		waitSec = defaultFeedWaitSec
	}

	sess := &downstreamSession{
		cfg:                 cfg,
		configURL:           configURL,
		feedURL:             feedURL,
		backfillURL:         backfillURL,
		feedLimit:           feedLimit,
		dataLimit:           dataLimit,
		waitSec:             waitSec,
		pendingFeedStatuses: make(map[statusTargetKey]db.InsertedStatusEvent),
	}
	if err = sess.bootstrap(ctx); err != nil {
		return err
	}
	return sess.runLoop(ctx)
}

func (s *downstreamSession) bootstrap(ctx context.Context) error {
	prevStations, err := db.GetStationsByUpstreamId(s.cfg.UpstreamID)
	if err != nil {
		return err
	}
	prevStationSet := make(map[uuid.UUID]struct{}, len(prevStations))
	for _, st := range prevStations {
		prevStationSet[st.Id] = struct{}{}
	}

	snap, err := fetchConfigSnapshot(ctx, s.cfg.AuthClient, s.configURL)
	if err != nil {
		return err
	}
	if err = s.applySnapshot(snap); err != nil {
		return err
	}

	storedLogID, hasLogID, dCursor, sCursor, err := db.GetUpstreamCursor(s.cfg.UpstreamID)
	if err != nil {
		return err
	}

	desired := desiredScopesFromSnapshot(snap)
	switch {
	case !hasLogID:
		// Brand-new downstream: position steady-state cursors at the snapshot watermark so
		// scoped backfill reconstructs 100% of permitted status history (and historical item_data
		// when BackfillFromZero is true) without scanning unauthorized stations.
		s.activeLogID = snap.LogID
		s.dataCursor = snap.LatestDataSeq
		s.statusCursor = snap.LatestStatusSeq
		s.dataCatchingUp = false
		s.statusCatchingUp = false
		if err = db.ResetUpstreamCursorAndClearScopes(s.cfg.UpstreamID, snap.LogID, s.dataCursor, s.statusCursor); err != nil {
			return err
		}
		if !s.cfg.BackfillFromZero {
			if err = db.SeedUpstreamSyncScopes(s.cfg.UpstreamID, desired, false, true); err != nil {
				return err
			}
		}
		s.cfg.log().Info("Initialized upstream relay cursors",
			"upstream_id", s.cfg.UpstreamID,
			"log_id", snap.LogID,
			"data_cursor", s.dataCursor,
			"status_cursor", s.statusCursor,
			"backfill_from_zero", s.cfg.BackfillFromZero,
		)
	case storedLogID != snap.LogID:
		s.cfg.log().Warn("Upstream log_id changed on connect, resetting relay cursors and scopes",
			"upstream_id", s.cfg.UpstreamID,
			"old_log_id", storedLogID,
			"new_log_id", snap.LogID,
		)
		s.activeLogID = snap.LogID
		s.dataCursor = snap.LatestDataSeq
		s.statusCursor = snap.LatestStatusSeq
		s.dataCatchingUp = false
		s.statusCatchingUp = false
		if err = db.ResetUpstreamCursorAndClearScopes(s.cfg.UpstreamID, snap.LogID, s.dataCursor, s.statusCursor); err != nil {
			return err
		}
	default:
		s.activeLogID = snap.LogID
		s.dataCursor = dCursor
		s.statusCursor = sCursor
		s.dataCatchingUp = dCursor < snap.LatestDataSeq
		s.statusCatchingUp = sCursor < snap.LatestStatusSeq

		// Smooth upgrade from earlier v2 servers whose upstream_sync_scopes ledger is initially empty:
		// mark already-known stations as data_synced=true (when !BackfillFromZero) to avoid
		// re-pulling multi-year item_data, while still bootstrapping 100% of status_events and
		// any newly granted stations' data.
		if !s.cfg.BackfillFromZero && len(prevStationSet) > 0 {
			storedScopes, scopeErr := db.GetUpstreamSyncScopes(s.cfg.UpstreamID)
			if scopeErr != nil {
				return scopeErr
			}
			if len(storedScopes) == 0 {
				var existingTargets []db.UpstreamScopeTarget
				for _, t := range desired {
					if _, existed := prevStationSet[t.StationID]; existed {
						existingTargets = append(existingTargets, t)
					}
				}
				if err = db.SeedUpstreamSyncScopes(s.cfg.UpstreamID, existingTargets, false, true); err != nil {
					return err
				}
			}
		}
	}

	s.cfgVer = snap.ConfigVersion

	if err = s.reconcileAndDrainStatus(ctx, snap); err != nil {
		return err
	}

	s.cfg.log().Info("Upstream HTTP relay connected",
		"upstream_id", s.cfg.UpstreamID,
		"url", s.cfg.BaseURL,
		"log_id", s.activeLogID,
		"config_version", s.cfgVer,
		"stations", len(snap.Stations),
		"data_cursor", s.dataCursor,
		"status_cursor", s.statusCursor,
		"data_catching_up", s.dataCatchingUp,
		"status_catching_up", s.statusCatchingUp,
		"pending_data_backfill_targets", len(s.pendingData),
	)
	if s.cfg.OnConnected != nil {
		s.cfg.OnConnected()
	}
	return nil
}

func (s *downstreamSession) runLoop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Interleave one scoped item_data backfill page per iteration so live /relay/feed
		// updates for other stations are never starved during multi-page historical backfill.
		if len(s.pendingData) > 0 {
			if err := s.stepDataBackfill(ctx); err != nil {
				switch {
				case errors.Is(err, errBackfillForbidden):
					s.cfg.log().Info("Upstream data backfill rejected as forbidden, refreshing config",
						"upstream_id", s.cfg.UpstreamID)
					if err = s.refreshConfig(ctx); err != nil {
						return err
					}
					continue
				case errors.Is(err, errBackfillLogIDChanged):
					if err = s.resetOnLogIDChange(ctx); err != nil {
						return err
					}
					continue
				default:
					return err
				}
			}
		}

		pollWait := s.waitSec
		if len(s.pendingData) > 0 || s.dataCatchingUp || s.statusCatchingUp {
			pollWait = 0
		}

		q := url.Values{}
		q.Set("data_after", strconv.FormatInt(s.dataCursor, 10))
		q.Set("status_after", strconv.FormatInt(s.statusCursor, 10))
		q.Set("cfg_ver", strconv.FormatInt(s.cfgVer, 10))
		q.Set("wait", strconv.Itoa(pollWait))
		q.Set("limit", strconv.Itoa(s.feedLimit))

		feed, err := fetchFeed(ctx, s.cfg.AuthClient, s.feedURL+"?"+q.Encode(), pollWait)
		if err != nil {
			return err
		}

		if feed.LogID != s.activeLogID {
			s.cfg.log().Warn("Upstream relay log_id changed, resetting cursors and scopes",
				"upstream_id", s.cfg.UpstreamID, "old_log_id", s.activeLogID, "new_log_id", feed.LogID)
			if err = s.resetOnLogIDChange(ctx); err != nil {
				return err
			}
			continue
		}

		if feed.ConfigVersion != s.cfgVer {
			s.cfg.log().Info("Upstream config_version changed, refreshing snapshot",
				"upstream_id", s.cfg.UpstreamID, "old_cfg_ver", s.cfgVer, "new_cfg_ver", feed.ConfigVersion)
			prevLogID := s.activeLogID
			if err = s.refreshConfig(ctx); err != nil {
				return err
			}
			if s.activeLogID != prevLogID {
				continue
			}
		}

		isDataBackfill := s.dataCatchingUp || feed.DataHasMore
		isStatusBackfill := s.statusCatchingUp || feed.StatusHasMore

		points := columnsToIngestPoints(feed.Columns, s.gpioItems, s.identifiers)
		events := statusEventsToIngest(feed.StatusEvents, s.identifiers)

		if len(points) > 0 || len(events) > 0 {
			res, err := db.Ingest(points, events, nil, &db.UpstreamCursorUpdate{
				UpstreamID:   s.cfg.UpstreamID,
				LogID:        s.activeLogID,
				DataCursor:   feed.NextDataSeq,
				StatusCursor: feed.NextStatusSeq,
			})
			if err != nil {
				return err
			}
			s.dataCursor = feed.NextDataSeq
			s.statusCursor = feed.NextStatusSeq
			if isStatusBackfill {
				if len(res.StatusEvents) > 0 || len(res.AppliedStatuses) > 0 {
					s.statusCatchupHadEvents = true
				}
				for _, ev := range res.AppliedStatuses {
					s.pendingFeedStatuses[statusTargetKey{stationID: ev.StationID, itemName: ev.ItemName}] = ev
				}
			}
			if s.cfg.Notifier != nil {
				s.cfg.Notifier.OnIngest(res, s.identifiers, IngestHints{
					DataBackfill:   isDataBackfill,
					StatusBackfill: isStatusBackfill,
				})
			}
		} else if feed.NextDataSeq != s.dataCursor || feed.NextStatusSeq != s.statusCursor {
			if err := db.SetUpstreamCursor(s.cfg.UpstreamID, s.activeLogID, feed.NextDataSeq, feed.NextStatusSeq); err != nil {
				return err
			}
			s.dataCursor = feed.NextDataSeq
			s.statusCursor = feed.NextStatusSeq
		}

		s.dataCatchingUp = feed.DataHasMore
		s.statusCatchingUp = feed.StatusHasMore
		if isStatusBackfill && !s.statusCatchingUp {
			if s.statusCatchupHadEvents && s.cfg.Notifier != nil {
				s.cfg.Notifier.OnStatusCatchupDone(sortedStatusEvents(s.pendingFeedStatuses), s.identifiers)
			}
			s.statusCatchupHadEvents = false
			clear(s.pendingFeedStatuses)
		}
	}
}

func (s *downstreamSession) applySnapshot(snap ConfigSnapshot) error {
	identifiers, err := applyConfigSnapshot(s.cfg, snap)
	if err != nil {
		return err
	}
	s.identifiers = identifiers
	s.gpioItems = extractGPIOItems(snap)
	return nil
}

func (s *downstreamSession) refreshConfig(ctx context.Context) error {
	snap, err := fetchConfigSnapshot(ctx, s.cfg.AuthClient, s.configURL)
	if err != nil {
		return err
	}
	if err = s.applySnapshot(snap); err != nil {
		return err
	}
	if snap.LogID != s.activeLogID {
		s.cfg.log().Warn("Upstream log_id changed during config refresh, resetting cursors and scopes",
			"upstream_id", s.cfg.UpstreamID, "old_log_id", s.activeLogID, "new_log_id", snap.LogID)
		return s.applyLogIDReset(ctx, snap)
	}
	s.cfgVer = snap.ConfigVersion
	return s.reconcileAndDrainStatus(ctx, snap)
}

func (s *downstreamSession) resetOnLogIDChange(ctx context.Context) error {
	snap, err := fetchConfigSnapshot(ctx, s.cfg.AuthClient, s.configURL)
	if err != nil {
		return err
	}
	if err = s.applySnapshot(snap); err != nil {
		return err
	}
	return s.applyLogIDReset(ctx, snap)
}

func (s *downstreamSession) applyLogIDReset(ctx context.Context, snap ConfigSnapshot) error {
	s.activeLogID = snap.LogID
	s.cfgVer = snap.ConfigVersion
	s.dataCursor = snap.LatestDataSeq
	s.statusCursor = snap.LatestStatusSeq
	s.dataCatchingUp = false
	s.statusCatchingUp = false
	s.statusCatchupHadEvents = false
	clear(s.pendingFeedStatuses)
	s.pendingData = nil
	s.dataHasAfter = false
	s.dataAfterMicro = 0

	if err := db.ResetUpstreamCursorAndClearScopes(s.cfg.UpstreamID, s.activeLogID, s.dataCursor, s.statusCursor); err != nil {
		return err
	}
	return s.reconcileAndDrainStatus(ctx, snap)
}

// reconcileAndDrainStatus diffs snap's permitted scope against upstream_sync_scopes, removes
// revoked targets, drains all pending status backfills synchronously, and updates pendingData.
func (s *downstreamSession) reconcileAndDrainStatus(ctx context.Context, snap ConfigSnapshot) error {
	for attempt := 0; attempt < maxBackfillRefreshRetries; attempt++ {
		pendingStatus, pendingData, err := reconcileUpstreamScopes(s.cfg.UpstreamID, snap)
		if err != nil {
			return err
		}
		if len(pendingStatus) > 0 {
			err = s.drainStatusBackfill(ctx, pendingStatus)
			if errors.Is(err, errBackfillForbidden) {
				s.cfg.log().Info("Upstream status backfill rejected as forbidden, refreshing config",
					"upstream_id", s.cfg.UpstreamID)
				snap, err = fetchConfigSnapshot(ctx, s.cfg.AuthClient, s.configURL)
				if err != nil {
					return err
				}
				if appErr := s.applySnapshot(snap); appErr != nil {
					return appErr
				}
				if snap.LogID != s.activeLogID {
					return s.applyLogIDReset(ctx, snap)
				}
				s.cfgVer = snap.ConfigVersion
				continue
			}
			if errors.Is(err, errBackfillLogIDChanged) {
				return s.resetOnLogIDChange(ctx)
			}
			if err != nil {
				return err
			}
		}
		s.pendingData, s.dataHasAfter, s.dataAfterMicro = mergePendingDataCursor(
			s.pendingData, s.dataHasAfter, s.dataAfterMicro, pendingData,
		)
		return nil
	}
	return errors.New("relay downstream: exceeded config refresh retries during status backfill")
}

// mergePendingDataCursor preserves the in-progress keyset cursor on prev[0] across a config
// refresh whenever prev[0] is still pending, avoiding a restart from page 1 on unrelated
// config_version bumps.
func mergePendingDataCursor(
	prev []db.UpstreamScopeTarget,
	prevHasAfter bool,
	prevAfterMicro int64,
	next []db.UpstreamScopeTarget,
) ([]db.UpstreamScopeTarget, bool, int64) {
	if !prevHasAfter || len(prev) == 0 || len(next) == 0 {
		return next, false, 0
	}
	active := prev[0]
	for i, t := range next {
		if t == active {
			if i > 0 {
				reordered := make([]db.UpstreamScopeTarget, len(next))
				reordered[0] = active
				copy(reordered[1:i+1], next[:i])
				copy(reordered[i+1:], next[i+1:])
				next = reordered
			}
			return next, true, prevAfterMicro
		}
	}
	return next, false, 0
}

func (s *downstreamSession) drainStatusBackfill(ctx context.Context, targets []db.UpstreamScopeTarget) error {
	remaining := targets
	hasAfter := false
	afterMicro := int64(0)
	afterSeq := int64(0)
	hadEvents := false
	appliedMap := make(map[statusTargetKey]db.InsertedStatusEvent)

	for len(remaining) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		batch := remaining
		if len(batch) > maxBackfillTargets {
			batch = batch[:maxBackfillTargets]
		}

		resp, err := fetchBackfill(ctx, s.cfg.AuthClient, s.backfillURL, syncwire.RelayBackfillRequest{
			Kind:       syncwire.BackfillKindStatus,
			Targets:    toWireTargets(batch),
			HasAfter:   hasAfter,
			AfterMicro: afterMicro,
			AfterSeq:   afterSeq,
			Limit:      s.feedLimit,
		})
		if err != nil {
			return err
		}
		if resp.LogID != s.activeLogID {
			return errBackfillLogIDChanged
		}
		if err = validateBackfillProgress(resp, len(batch)); err != nil {
			return err
		}

		events := statusEventsToIngest(resp.StatusEvents, s.identifiers)
		completed := batch[:resp.CompletedCount]

		res, err := db.IngestBackfill(nil, events, &db.UpstreamScopeUpdate{
			UpstreamID:   s.cfg.UpstreamID,
			Targets:      completed,
			StatusSynced: true,
		})
		if err != nil {
			return err
		}
		if len(res.StatusEvents) > 0 || len(res.AppliedStatuses) > 0 {
			hadEvents = true
		}
		for _, ev := range res.AppliedStatuses {
			appliedMap[statusTargetKey{stationID: ev.StationID, itemName: ev.ItemName}] = ev
		}
		if s.cfg.Notifier != nil && (len(res.StatusEvents) > 0 || len(res.AppliedStatuses) > 0) {
			s.cfg.Notifier.OnIngest(res, s.identifiers, IngestHints{StatusBackfill: true})
		}

		remaining = remaining[resp.CompletedCount:]
		if resp.HasMore && resp.HasNextCursor {
			hasAfter = true
			afterMicro = resp.NextAfterMicro
			afterSeq = resp.NextAfterSeq
		} else {
			hasAfter = false
			afterMicro = 0
			afterSeq = 0
		}
	}

	if hadEvents && s.cfg.Notifier != nil {
		s.cfg.Notifier.OnStatusCatchupDone(sortedStatusEvents(appliedMap), s.identifiers)
	}
	return nil
}

func (s *downstreamSession) stepDataBackfill(ctx context.Context) error {
	batch := s.pendingData
	if len(batch) > maxBackfillTargets {
		batch = batch[:maxBackfillTargets]
	}

	resp, err := fetchBackfill(ctx, s.cfg.AuthClient, s.backfillURL, syncwire.RelayBackfillRequest{
		Kind:       syncwire.BackfillKindData,
		Targets:    toWireTargets(batch),
		HasAfter:   s.dataHasAfter,
		AfterMicro: s.dataAfterMicro,
		Limit:      s.dataLimit,
	})
	if err != nil {
		return err
	}
	if resp.LogID != s.activeLogID {
		return errBackfillLogIDChanged
	}
	if err = validateBackfillProgress(resp, len(batch)); err != nil {
		return err
	}

	points := columnsToIngestPoints(resp.Columns, s.gpioItems, s.identifiers)
	completed := batch[:resp.CompletedCount]

	res, err := db.IngestBackfill(points, nil, &db.UpstreamScopeUpdate{
		UpstreamID: s.cfg.UpstreamID,
		Targets:    completed,
		DataSynced: true,
	})
	if err != nil {
		return err
	}
	if s.cfg.Notifier != nil && len(res.DataPoints) > 0 {
		s.cfg.Notifier.OnIngest(res, s.identifiers, IngestHints{DataBackfill: true})
	}

	s.pendingData = s.pendingData[resp.CompletedCount:]
	if resp.HasMore && resp.HasNextCursor {
		s.dataHasAfter = true
		s.dataAfterMicro = resp.NextAfterMicro
	} else {
		s.dataHasAfter = false
		s.dataAfterMicro = 0
	}
	return nil
}

func validateBackfillProgress(resp syncwire.RelayBackfill, batchLen int) error {
	if resp.CompletedCount < 0 || resp.CompletedCount > batchLen {
		return fmt.Errorf("relay backfill completed_count %d out of range [0, %d]", resp.CompletedCount, batchLen)
	}
	if !resp.HasMore && resp.CompletedCount != batchLen {
		return fmt.Errorf("relay backfill ended without has_more after %d/%d targets", resp.CompletedCount, batchLen)
	}
	if resp.HasMore && resp.CompletedCount == 0 && !resp.HasNextCursor {
		return errors.New("relay backfill made no progress")
	}
	return nil
}

func desiredScopesFromSnapshot(snap ConfigSnapshot) []db.UpstreamScopeTarget {
	seen := make(map[db.UpstreamScopeTarget]struct{})
	for _, st := range snap.Stations {
		seen[db.UpstreamScopeTarget{StationID: st.Id, ItemName: ""}] = struct{}{}
		for _, it := range st.Items {
			seen[db.UpstreamScopeTarget{StationID: st.Id, ItemName: it.Name}] = struct{}{}
		}
	}
	targets := make([]db.UpstreamScopeTarget, 0, len(seen))
	for t := range seen {
		targets = append(targets, t)
	}
	sort.Slice(targets, func(i, j int) bool {
		if a, b := targets[i].StationID.String(), targets[j].StationID.String(); a != b {
			return a < b
		}
		return targets[i].ItemName < targets[j].ItemName
	})
	return targets
}

func reconcileUpstreamScopes(upstreamID int, snap ConfigSnapshot) (pendingStatus, pendingData []db.UpstreamScopeTarget, err error) {
	desired := desiredScopesFromSnapshot(snap)
	desiredSet := make(map[db.UpstreamScopeTarget]struct{}, len(desired))
	for _, t := range desired {
		desiredSet[t] = struct{}{}
	}

	stored, err := db.GetUpstreamSyncScopes(upstreamID)
	if err != nil {
		return nil, nil, err
	}

	var removed []db.UpstreamScopeTarget
	for t := range stored {
		if _, ok := desiredSet[t]; !ok {
			removed = append(removed, t)
		}
	}
	if len(removed) > 0 {
		if err = db.DeleteUpstreamSyncScopes(upstreamID, removed); err != nil {
			return nil, nil, err
		}
	}

	for _, t := range desired {
		state := stored[t]
		if !state.StatusSynced {
			pendingStatus = append(pendingStatus, t)
		}
		if t.ItemName != "" && !state.DataSynced {
			pendingData = append(pendingData, t)
		}
	}
	return pendingStatus, pendingData, nil
}

func toWireTargets(targets []db.UpstreamScopeTarget) []syncwire.BackfillTarget {
	out := make([]syncwire.BackfillTarget, len(targets))
	for i, t := range targets {
		out[i] = syncwire.BackfillTarget{
			StationID: t.StationID,
			ItemName:  t.ItemName,
		}
	}
	return out
}

func isConfigItemGPIO(it ConfigItem) bool {
	return it.IsGPIO || it.Type == "gpio_state"
}

func extractGPIOItems(snap ConfigSnapshot) map[db.UpstreamScopeTarget]struct{} {
	var out map[db.UpstreamScopeTarget]struct{}
	for _, st := range snap.Stations {
		for _, it := range st.Items {
			if isConfigItemGPIO(it) {
				if out == nil {
					out = make(map[db.UpstreamScopeTarget]struct{})
				}
				out[db.UpstreamScopeTarget{StationID: st.Id, ItemName: it.Name}] = struct{}{}
			}
		}
	}
	return out
}

func columnsToIngestPoints(
	cols []syncwire.DataColumn,
	gpioItems map[db.UpstreamScopeTarget]struct{},
	allowedStations map[uuid.UUID]string,
) []db.IngestPoint {
	total := 0
	for _, col := range cols {
		if allowedStations != nil {
			if _, ok := allowedStations[col.StationID]; !ok {
				continue
			}
		}
		total += len(col.Timestamps)
	}
	points := make([]db.IngestPoint, 0, total)
	for _, col := range cols {
		if allowedStations != nil {
			if _, ok := allowedStations[col.StationID]; !ok {
				continue
			}
		}
		_, isGPIO := gpioItems[db.UpstreamScopeTarget{StationID: col.StationID, ItemName: col.ItemName}]
		for i, ts := range col.Timestamps {
			points = append(points, db.IngestPoint{
				StationID:  col.StationID,
				ItemName:   col.ItemName,
				RecordedAt: time.UnixMilli(ts),
				Value:      col.Values[i],
				IsGPIO:     isGPIO,
			})
		}
	}
	return points
}

func statusEventsToIngest(src []syncwire.StatusEvent, allowedStations map[uuid.UUID]string) []db.IngestStatusEvent {
	events := make([]db.IngestStatusEvent, 0, len(src))
	for _, ev := range src {
		if allowedStations != nil {
			if _, ok := allowedStations[ev.StationID]; !ok {
				continue
			}
		}
		events = append(events, db.IngestStatusEvent{
			StationID: ev.StationID,
			ItemName:  ev.ItemName,
			ChangedAt: time.UnixMilli(ev.ChangedAt),
			Status:    ev.Status,
			Detail:    ev.Detail,
		})
	}
	return events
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

func fetchBackfill(ctx context.Context, client *upstreamauth.Client, url string, body syncwire.RelayBackfillRequest) (syncwire.RelayBackfill, error) {
	reqCtx, cancel := context.WithTimeout(ctx, backfillRequestTimeout)
	defer cancel()

	payload, err := json.Marshal(body)
	if err != nil {
		return syncwire.RelayBackfill{}, err
	}

	resp, err := client.DoWithAuth(reqCtx, func(token string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return req, nil
	})
	if err != nil {
		return syncwire.RelayBackfill{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusForbidden {
		return syncwire.RelayBackfill{}, errBackfillForbidden
	}
	if resp.StatusCode != http.StatusOK {
		return syncwire.RelayBackfill{}, fmt.Errorf("relay backfill HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, syncwire.DefaultMaxFrameBytes))
	if err != nil {
		return syncwire.RelayBackfill{}, err
	}
	return syncwire.DecodeRelayBackfill(raw)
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
			if isConfigItemGPIO(it) {
				if n, err := db.EnsureItemNoStatus(stCfg.Id, it.Name); err != nil {
					return nil, err
				} else if n > 0 {
					configChanged = true
				}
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

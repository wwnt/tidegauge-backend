package controller

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"tide/internal/common"
	"tide/internal/custype"
	"tide/internal/lifecycle"
	"tide/internal/pubsub"
	"tide/tide_server/auth"
	"tide/tide_server/auth/permission"
	"tide/tide_server/auth/usermanager"
	"tide/tide_server/db"
	"tide/tide_server/global"
	"tide/tide_server/gnsssync"
	"tide/tide_server/relay"
	"tide/tide_server/syncstation"

	"github.com/google/uuid"
)

var (
	// upstreamMu serializes upstream create/update/delete lifecycle transitions.
	// Lock ordering: always acquire upstreamMu before editMu, and never hold editMu
	// while waiting for an upstream sync goroutine to exit.
	upstreamMu sync.Mutex
	editMu     sync.Mutex

	serverLifecycle *lifecycle.Lifecycle

	hub *SyncHub

	userManager   auth.UserManager
	authorization auth.Permission

	feedNotifier  *relay.FeedNotifier
	stationServer *syncstation.Server
	relayServer   *relay.Server
	gnssServer    = &gnsssync.Server{}
)

const (
	// defaultJwtExpire 是配置里没有 jwt.expire 时的令牌有效期。
	defaultJwtExpire = 6 * time.Hour

	// schema.sql 里预置的超级管理员账号及其初始密码（与 schema.sql 的 insert 保持一致）。
	schemaDefaultAdminUsername = "tgm-admin"
	schemaDefaultAdminPassword = "123456"
)

func Init(lc *lifecycle.Lifecycle) {
	if lc == nil {
		lc = lifecycle.New(context.Background())
	}
	serverLifecycle = lc

	db.Init()
	lc.OnCleanup("postgres", func(context.Context) error {
		db.CloseDB()
		return nil
	})

	configureExternalHTTPClient(global.Config.ExternalSea.Proxy)
	if !disableExternalSeaRefresh {
		startExternalSeaRefresh(lc)
	}

	key, ephemeral, err := usermanager.ResolveSigningKey(global.Config.Jwt.Secret)
	if err != nil {
		slog.Error("Failed to initialize JWT signing key", "error", err)
		os.Exit(1)
	}
	if ephemeral {
		slog.Warn("jwt.secret is not configured; using an ephemeral signing key (all active sessions will expire on server restart)")
	} else if len(key) < usermanager.MinRecommendedSigningKeyBytes {
		slog.Warn("jwt.secret is shorter than recommended length for HS256",
			"length", len(key), "recommended_min", usermanager.MinRecommendedSigningKeyBytes)
	}
	expire := global.Config.Jwt.Expire * time.Second
	if expire <= 0 {
		expire = defaultJwtExpire
		slog.Warn("jwt.expire is not configured, using default", "expire", expire)
	}
	jwtManager := usermanager.NewJwt(
		db.TideDB,
		key,
		"navi-tech.net",
		expire,
	)
	if jwtManager.CheckUserPwd(schemaDefaultAdminUsername, schemaDefaultAdminPassword) {
		slog.Error("SECURITY: the built-in super admin still uses the default password from schema.sql; change it now",
			"username", schemaDefaultAdminUsername)
	}
	userManager = jwtManager

	authorization = permission.NewPostgres(db.TideDB)

	dataBroker := pubsub.NewBroker()
	delayedDataBroker := pubsub.NewDelayedBroker(dataBroker, global.Config.Tide.DataDelaySec*time.Second)
	missingDataBroker := pubsub.NewBroker()
	statusBroker := pubsub.NewBroker()
	statusEventBroker := pubsub.NewBroker()
	configBroker := pubsub.NewBroker()
	hub = NewSyncHub(dataBroker, delayedDataBroker, missingDataBroker, statusBroker, statusEventBroker, configBroker, userManager, authorization)

	feedNotifier = relay.NewFeedNotifier()
	stationServer = &syncstation.Server{
		InfoSyncer:     stationInfoSyncer{},
		Notifier:       stationIngestNotifier{},
		RemoteAddrFunc: requestRemoteAddr,
		Logger:         slog.Default(),
	}
	lc.OnStop("sync-station-sessions", stationServer.CloseAll)
	relayServer = &relay.Server{
		Auth: relay.AuthDeps{
			Permission:          authorization,
			UsernameFromRequest: requestUsername,
			RoleFromRequest:     requestRole,
		},
		Notifier:     feedNotifier,
		DataDelaySec: func() time.Duration { return global.Config.Tide.DataDelaySec * time.Second },
		Logger:       slog.Default(),
	}

	gnssStations := make(map[string]gnsssync.StationPolicy, len(global.Config.Tide.Gnss.Stations))
	for id, cfg := range global.Config.Tide.Gnss.Stations {
		gnssStations[id] = gnsssync.StationPolicy{
			Dir:   cfg.Dir,
			Token: cfg.Token,
		}
	}
	gnssServer = &gnsssync.Server{
		StorageRoot:  global.Config.Tide.Gnss.Storage,
		MaxFileBytes: int64(global.Config.Tide.Gnss.MaxFileMB) << 20,
		Stations:     gnssStations,
		LookupLocalToken: func(identifier string) (string, bool, error) {
			_, tok, err := db.GetLocalStationAuthByIdentifier(identifier)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return "", false, nil
				}
				return "", false, err
			}
			return tok, true, nil
		},
		Logger: slog.Default(),
	}
	if gnssServer.Enabled() {
		lc.Go("gnss-cleanup", gnssServer.StartCleanupLoop)
	}

	upstreams, err := db.GetUpstreams()
	if err != nil {
		slog.Error("Failed to get upstreams", "error", err)
		os.Exit(1)
	}
	for _, upstream := range upstreams {
		startSync(lc, upstream)
	}
	startV1StationReceiver(lc)

	r := setupRouter()
	startHTTPServer(lc, r)
}

func bumpConfigAndNotify() {
	if _, err := db.BumpConfigVersion(); err != nil {
		slog.Error("Failed to bump config_version", "error", err)
	}
	if feedNotifier != nil {
		feedNotifier.Notify()
	}
}

type ingestPublishOpts struct {
	Delayed        bool
	DataBackfill   bool
	StatusBackfill bool
}

func publishIngestResult(res db.IngestResult, identifiers map[uuid.UUID]string, opts ingestPublishOpts) {
	if hub != nil {
		for _, pt := range res.DataPoints {
			stationItem := common.StationItemStruct{StationId: pt.StationID, ItemName: pt.ItemName}
			data := common.DataTimeStruct{
				Value:       pt.Value,
				Millisecond: custype.ToUnixMs(pt.RecordedAt),
			}
			if opts.DataBackfill {
				if opts.Delayed {
					hub.Publish(BrokerMissingData, forwardDataStruct{
						Type:              kMsgMissData,
						StationItemStruct: stationItem,
						DataTimeStruct:    data,
					}, stationItem)
				}
				continue
			}
			msgType := kMsgData
			if pt.IsGPIO {
				msgType = kMsgDataGpio
			}
			msg := forwardDataStruct{
				Type:              msgType,
				StationItemStruct: stationItem,
				DataTimeStruct:    data,
			}
			if opts.Delayed {
				hub.PublishDelayedData(msg, stationItem)
			} else {
				hub.Publish(BrokerData, msg, stationItem)
			}
		}

		// Broadcast only live status transitions that actually advanced current stations/items state.
		// Historical catch-up batches suppress per-event broadcasts and emit a single Resync frame
		// (plus coalesced legacy v1 status updates) once catch-up completes.
		if !opts.StatusBackfill {
			for _, ev := range res.AppliedStatuses {
				identifier := identifiers[ev.StationID]
				hub.Publish(BrokerStatusEvent, SendMsgStruct{
					Type: kMsgStatusEvent,
					Body: StatusEventBody{
						Seq:        ev.Seq,
						StationId:  ev.StationID,
						Identifier: identifier,
						ItemName:   ev.ItemName,
						Status:     ev.Status,
						Detail:     ev.Detail,
						ChangedAt:  custype.ToUnixMs(ev.ChangedAt),
					},
				}, nil)
				publishLegacyStatus(ev, identifier)
			}
		}
	}

	if feedNotifier != nil && (len(res.DataPoints) > 0 || len(res.StatusEvents) > 0) {
		feedNotifier.Notify()
	}
}

func publishLegacyStatus(ev db.InsertedStatusEvent, identifier string) {
	if ev.ItemName == "" {
		hub.Publish(BrokerStatus, SendMsgStruct{
			Type: kMsgUpdateStationStatus,
			Body: common.StationStatusStruct{
				StationId:          ev.StationID,
				Identifier:         identifier,
				StatusChangeStruct: common.StatusChangeStruct{Status: ev.Status, ChangedAt: custype.ToUnixMs(ev.ChangedAt)},
			},
		}, nil)
	} else {
		hub.Publish(BrokerStatus, SendMsgStruct{
			Type: kMsgUpdateItemStatus,
			Body: common.FullItemStatusStruct{
				StationId:  ev.StationID,
				Identifier: identifier,
				RowIdItemStatusStruct: common.RowIdItemStatusStruct{
					RowId: ev.Seq,
					ItemStatusStruct: common.ItemStatusStruct{
						ItemName:           ev.ItemName,
						StatusChangeStruct: common.StatusChangeStruct{Status: ev.Status, ChangedAt: custype.ToUnixMs(ev.ChangedAt)},
					},
				},
			},
		}, nil)
	}
}

func publishStatusCatchupDone(applied []db.InsertedStatusEvent, identifiers map[uuid.UUID]string) {
	if hub == nil {
		return
	}
	hub.Publish(BrokerStatusEvent, SendMsgStruct{Type: kMsgResync}, nil)
	for _, ev := range applied {
		publishLegacyStatus(ev, identifiers[ev.StationID])
	}
}

type stationInfoSyncer struct{}

func (stationInfoSyncer) SyncStationInfo(stationID uuid.UUID, info common.StationInfoStruct) error {
	ok, changed := SyncStationInfo(stationID, info)
	if !ok {
		return errors.New("failed to sync station info")
	}
	if changed {
		bumpConfigAndNotify()
	}
	return nil
}

type stationIngestNotifier struct{}

func (stationIngestNotifier) OnIngest(res db.IngestResult, identifiers map[uuid.UUID]string, hints syncstation.IngestHints) {
	publishIngestResult(res, identifiers, ingestPublishOpts{
		Delayed:        hints.Delayed,
		DataBackfill:   hints.DataBackfill,
		StatusBackfill: hints.StatusBackfill,
	})
}

func (stationIngestNotifier) OnStatusCatchupDone(applied []db.InsertedStatusEvent, identifiers map[uuid.UUID]string) {
	publishStatusCatchupDone(applied, identifiers)
}

type relayDownstreamNotifier struct{}

func (relayDownstreamNotifier) OnConfigChanged(available common.UUIDStringsMap) {
	if hub != nil {
		if len(available) > 0 {
			hub.BroadcastAvailableChange(available)
		}
		hub.Publish(BrokerStatusEvent, SendMsgStruct{Type: kMsgResync}, nil)
	}
	if feedNotifier != nil {
		feedNotifier.Notify()
	}
}

func (relayDownstreamNotifier) OnIngest(res db.IngestResult, identifiers map[uuid.UUID]string, hints relay.IngestHints) {
	publishIngestResult(res, identifiers, ingestPublishOpts{
		DataBackfill:   hints.DataBackfill,
		StatusBackfill: hints.StatusBackfill,
	})
}

func (relayDownstreamNotifier) OnStatusCatchupDone(applied []db.InsertedStatusEvent, identifiers map[uuid.UUID]string) {
	publishStatusCatchupDone(applied, identifiers)
}

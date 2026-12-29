package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"tide/internal/lifecycle"
	"tide/internal/upstreamauth"
	"tide/tide_server/db"
	"tide/tide_server/relay"

	"github.com/hashicorp/yamux"
)

const upstreamAvailableClearFailures = 2

var upstreamRetryInterval = 10 * time.Second

// recvConnections holds active upstream sync states and legacy v1 station yamux sessions.
var recvConnections sync.Map

type upstreamSyncState struct {
	config     db.Upstream
	httpClient *upstreamauth.Client
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
}

func startSync(lc *lifecycle.Lifecycle, upstreamCfg db.Upstream) {
	parent := context.Background()
	if lc != nil {
		parent = lc.Context()
	}
	ctx, cancel := context.WithCancel(parent)
	httpClient := &http.Client{}
	authClient, authErr := upstreamauth.NewClient(upstreamauth.Config{
		BaseURL:      upstreamCfg.Url,
		Username:     upstreamCfg.Username,
		Password:     upstreamCfg.Password,
		LoginPath:    loginPath,
		LoginTimeout: 10 * time.Second,
		HTTPClient:   httpClient,
	})
	if authErr != nil {
		slog.Error("Failed to init upstream auth client", "upstream_id", upstreamCfg.Id, "url", upstreamCfg.Url, "error", authErr)
	}

	upstream := &upstreamSyncState{
		config:     upstreamCfg,
		httpClient: authClient,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
	}
	recvConnections.Store(upstreamCfg.Id, upstream)

	run := func(context.Context) {
		defer close(upstream.done)
		defer cancel()
		fetchUpstreamLoop(upstream)
	}
	if lc != nil {
		lc.Go("upstream-sync", run)
		return
	}
	go run(ctx)
}

// stopUpstreamSync cancels an active upstream sync loop (if any) and waits for its goroutine
// to finish cleanup. Callers must not hold editMu because the sync loop acquires editMu while
// applying configuration snapshots.
func stopUpstreamSync(upstreamID int) {
	value, ok := recvConnections.LoadAndDelete(upstreamID)
	if !ok {
		return
	}
	old, ok := value.(*upstreamSyncState)
	if !ok {
		return
	}
	if old.cancel != nil {
		old.cancel()
	}
	if old.done != nil {
		<-old.done
	}
}

func clearUpstreamAvailable(upstreamID int) {
	n, err := db.RemoveAvailableByUpstreamId(upstreamID)
	if err != nil {
		slog.Error("Failed to remove available items by upstream ID", "upstream_id", upstreamID, "error", err)
		return
	}
	if n > 0 {
		bumpConfigAndNotify()
	}
}

func fetchUpstreamLoop(upstream *upstreamSyncState) {
	consecutiveFailures := 0
	for {
		if upstream.httpClient != nil {
			started := time.Now()
			err := relay.RunDownstreamSync(upstream.ctx, relay.DownstreamConfig{
				UpstreamID:  upstream.config.Id,
				BaseURL:     upstream.config.Url,
				AuthClient:  upstream.httpClient,
				EditLock:    &editMu,
				Notifier:    relayDownstreamNotifier{},
				OnConnected: func() { consecutiveFailures = 0 },
				Logger:      slog.Default(),
			})
			dur := time.Since(started).Round(time.Millisecond)
			if err == nil || errors.Is(err, context.Canceled) {
				clearUpstreamAvailable(upstream.config.Id)
				if upstream.ctx.Err() != nil {
					return
				}
			} else if errors.Is(err, relay.ErrRelayUnsupported) {
				consecutiveFailures = 0
				slog.Info("Upstream does not expose HTTP relay, falling back to legacy v1", "upstream_id", upstream.config.Id, "url", upstream.config.Url)
				dialUpstream(upstream)
			} else {
				consecutiveFailures++
				slog.Warn("Upstream HTTP relay sync disconnected, retrying",
					"upstream_id", upstream.config.Id,
					"url", upstream.config.Url,
					"duration", dur,
					"consecutive_failures", consecutiveFailures,
					"error", err,
				)
				// Keep items marked available across a single transient disconnect/EOF so
				// brief network jitters or upstream restarts do not flap availability or bump
				// config_version. Clear only after consecutive failures confirm an outage.
				if consecutiveFailures >= upstreamAvailableClearFailures {
					clearUpstreamAvailable(upstream.config.Id)
				}
			}
		}

		if upstream.ctx.Err() != nil {
			return
		}
		timer := time.NewTimer(upstreamRetryInterval)
		select {
		case <-timer.C:
		case <-upstream.ctx.Done():
			timer.Stop()
			return
		}
	}
}

func dialUpstream(upstream *upstreamSyncState) {
	if upstream.httpClient == nil {
		slog.Debug("Upstream auth client unavailable", "url", upstream.config.Url)
		return
	}

	resp, err := upstream.httpClient.DoWithAuth(upstream.ctx, func(token string) (*http.Request, error) {
		return newSyncUpgradeRequest(upstream.ctx, upstream.config.Url+syncPath, token)
	})
	if err != nil {
		slog.Debug("Upstream connection failed", "url", upstream.config.Url, "error", err)
		return
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized {
		slog.Debug("Upstream authentication failed", "url", upstream.config.Url, "status", "unauthorized")
		return
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		slog.Debug("Unexpected upstream sync status", "url", upstream.config.Url, "status", resp.StatusCode)
		return
	}
	slog.Debug("Sync client connected", "url", upstream.config.Url)

	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		slog.Error("Response body does not implement io.ReadWriteCloser", "url", upstream.config.Url)
		return
	}
	handleSyncClientConn(conn, upstream)
}

func newSyncUpgradeRequest(ctx context.Context, syncURL, bearerToken string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, syncURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	addAuthorization(req, bearerToken)
	return req, nil
}

func handleSyncClientConn(conn io.ReadWriteCloser, upstream *upstreamSyncState) {
	cnf := yamux.DefaultConfig()
	cnf.EnableKeepAlive = false
	cnf.ConnectionWriteTimeout = 120 * time.Second
	session, err := yamux.Client(conn, cnf)
	if err != nil {
		slog.Error("Failed to create yamux client session", "url", upstream.config.Url, "error", err)
		return
	}
	defer func() {
		slog.Debug("Sync client connection closed", "url", upstream.config.Url)
		_ = session.Close()
		clearUpstreamAvailable(upstream.config.Id)
	}()

	if upstream.ctx != nil {
		sessionDone := make(chan struct{})
		defer close(sessionDone)
		go func() {
			select {
			case <-upstream.ctx.Done():
				_ = session.Close()
			case <-sessionDone:
			}
		}()
	}

	stream1, err := session.Open()
	if err != nil {
		slog.Error("Failed to open stream1", "url", upstream.config.Url, "error", err)
		return
	}
	stream2, err := session.Open()
	if err != nil {
		slog.Error("Failed to open stream2", "url", upstream.config.Url, "error", err)
		return
	}

	if !fullSyncConfigClient(stream2, upstream) {
		return
	}
	_ = stream2.Close()

	go func() {
		defer func() { _ = session.Close() }()
		for {
			stream3, err := session.Open()
			if err != nil {
				slog.Error("Failed to open stream3", "url", upstream.config.Url, "error", err)
				return
			}
			stream4, err := session.Open()
			if err != nil {
				slog.Error("Failed to open stream4", "url", upstream.config.Url, "error", err)
				return
			}
			if !fillMissDataClient(stream4) {
				return
			}
			_ = stream4.Close()

			syncDataClient(stream3)
			_ = stream3.Close()
		}
	}()

	incrementSyncConfigClient(stream1, upstream)
}

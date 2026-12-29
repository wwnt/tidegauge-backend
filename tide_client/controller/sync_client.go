package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"
	"tide/tide_client/db"
	"tide/tide_client/device"
	"tide/tide_client/device/camera"
	"tide/tide_client/global"

	"github.com/hashicorp/yamux"
)

const (
	syncBatchLimit          = 500
	stationHandshakeTimeout = 60 * time.Second
	stationBatchTimeout     = 60 * time.Second
)

var stationInfo = common.StationInfoStruct{
	Devices: make(map[string]map[string]string),
}

// onvifSnapshot is overridden in tests to avoid binding/listening to real sockets.
var onvifSnapshot = camera.OnvifSnapshot

func runSyncLoop(ctx context.Context, notify <-chan struct{}) {
	const baseDelay, maxDelay = 10 * time.Second, 10 * time.Minute
	const stableConn = time.Minute
	delay := baseDelay

	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := syncOnce(ctx, global.Config.Server, global.Config.Token, stationInfo, gpioItemSlice(), notify)
		if ctx.Err() != nil {
			return
		}
		dur := time.Since(started).Round(time.Millisecond)
		if dur > stableConn {
			delay = baseDelay
		}
		slog.Warn("Sync session ended, backing off before reconnect",
			"server", global.Config.Server,
			"duration", dur,
			"backoff", delay,
			"error", err,
		)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

func gpioItemSlice() []string {
	set := device.GPIOItems()
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func newStationHTTPClient() (*http.Client, func()) {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          make(map[string]func(string, *tls.Conn) http.RoundTripper),
	}
	return &http.Client{Transport: tr}, tr.CloseIdleConnections
}

func syncOnce(ctx context.Context, baseURL, token string, info common.StationInfoStruct, gpioItems []string, notify <-chan struct{}) error {
	endpoint, err := syncwire.StationURL(baseURL)
	if err != nil {
		return err
	}
	httpClient, cleanup := newStationHTTPClient()
	defer cleanup()
	headers := make(http.Header)
	if info.Identifier != "" {
		headers.Set("X-Station-Identifier", info.Identifier)
	}
	if tok := strings.TrimSpace(token); tok != "" {
		headers.Set("Authorization", "Bearer "+tok)
	}
	conn, resp, err := syncwire.DoUpgrade(ctx, httpClient, endpoint, headers)
	if resp != nil && err != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	slog.Info("Connected to server", "server", endpoint)

	return serveClientConn(ctx, conn, info, gpioItems, notify)
}

func serveClientConn(ctx context.Context, conn io.ReadWriteCloser, info common.StationInfoStruct, gpioItems []string, notify <-chan struct{}) error {
	cfg := yamux.DefaultConfig()
	cfg.KeepAliveInterval = 30 * time.Second
	cfg.ConnectionWriteTimeout = 30 * time.Second
	cfg.LogOutput = io.Discard

	session, err := yamux.Client(conn, cfg)
	if err != nil {
		return fmt.Errorf("create yamux client: %w", err)
	}
	defer func() { _ = session.Close() }()

	stream, err := session.Open()
	if err != nil {
		return fmt.Errorf("open main stream: %w", err)
	}
	defer func() { _ = stream.Close() }()

	if ctx != nil {
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = session.Close()
			case <-done:
			}
		}()
	}

	// Accept reverse ONVIF camera command streams opened by the server.
	go acceptCommandStreams(session)

	return runUploadSession(ctx, session, stream, info, gpioItems, notify)
}

func runUploadSession(
	ctx context.Context,
	session *yamux.Session,
	stream net.Conn,
	info common.StationInfoStruct,
	gpioItems []string,
	notify <-chan struct{},
) error {
	localState, err := db.GetSyncState()
	if err != nil {
		return fmt.Errorf("get local sync_state: %w", err)
	}

	_ = stream.SetDeadline(time.Now().Add(stationHandshakeTimeout))
	if err := syncwire.WriteJSONFrame(stream, syncwire.FrameHello, syncwire.Hello{
		Identifier:  info.Identifier,
		ClientLogID: localState.ClientLogID,
		ServerLogID: localState.ServerLogID,
		Devices:     info.Devices,
		Cameras:     info.Cameras,
		GPIOItems:   gpioItems,
	}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}

	kind, payload, err := syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
	_ = stream.SetDeadline(time.Time{})
	if err != nil {
		return fmt.Errorf("read hello ack: %w", err)
	}
	if kind != syncwire.FrameHelloAck {
		return fmt.Errorf("expected FrameHelloAck (%d), got %d", syncwire.FrameHelloAck, kind)
	}
	var ack syncwire.HelloAck
	if err := syncwire.DecodeJSON(payload, &ack); err != nil {
		return fmt.Errorf("decode hello ack: %w", err)
	}

	state, err := db.ReconcileSyncState(ack.ServerLogID, ack.AckedDataSeq, ack.AckedStatusSeq)
	if err != nil {
		return fmt.Errorf("reconcile sync state: %w", err)
	}
	if localState.ServerLogID != "" && localState.ServerLogID != state.ServerLogID {
		slog.Warn("Server log_id changed, resetting upload cursor",
			"old_server_log_id", localState.ServerLogID,
			"new_server_log_id", state.ServerLogID,
			"acked_data_seq", state.AckedDataSeq,
			"acked_status_seq", state.AckedStatusSeq,
		)
	} else if state.AckedDataSeq < localState.AckedDataSeq || state.AckedStatusSeq < localState.AckedStatusSeq {
		slog.Warn("Upload cursor rewound by server",
			"old_data_seq", localState.AckedDataSeq,
			"new_data_seq", state.AckedDataSeq,
			"old_status_seq", localState.AckedStatusSeq,
			"new_status_seq", state.AckedStatusSeq,
		)
	}
	slog.Info("Sync handshake completed",
		"server_log_id", state.ServerLogID,
		"acked_data_seq", state.AckedDataSeq,
		"acked_status_seq", state.AckedStatusSeq,
	)

	dataSeq := state.AckedDataSeq
	statusSeq := state.AckedStatusSeq
	var (
		catchupActive  bool
		catchupBatches int
		catchupPoints  int
		catchupEvents  int
		catchupStart   time.Time
	)

	for {
		batch, err := db.ReadNextBatch(dataSeq, statusSeq, syncBatchLimit)
		if err != nil {
			return fmt.Errorf("read next batch: %w", err)
		}
		if batch.Empty() {
			if catchupActive {
				slog.Info("Backfill catch-up completed",
					"batches", catchupBatches,
					"points", catchupPoints,
					"events", catchupEvents,
					"acked_data_seq", dataSeq,
					"acked_status_seq", statusSeq,
					"duration", time.Since(catchupStart).Round(time.Millisecond),
				)
			}
			catchupActive = false
			catchupBatches = 0
			catchupPoints = 0
			catchupEvents = 0
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-session.CloseChan():
				return errors.New("sync session closed")
			case <-notify:
				continue
			}
		}

		if catchupBatches == 0 {
			catchupStart = time.Now()
		}
		if batch.DataHasMore || batch.StatusHasMore {
			catchupActive = true
		}
		batchPoints := 0
		for _, col := range batch.Columns {
			batchPoints += len(col.Timestamps)
		}

		encoded, err := syncwire.EncodeBatch(batch)
		if err != nil {
			return fmt.Errorf("encode batch: %w", err)
		}
		_ = stream.SetDeadline(time.Now().Add(stationBatchTimeout))
		if err := syncwire.WriteFrame(stream, syncwire.FramePushBatch, encoded); err != nil {
			_ = stream.SetDeadline(time.Time{})
			return fmt.Errorf("write push batch: %w", err)
		}

		kind, payload, err := syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
		_ = stream.SetDeadline(time.Time{})
		if err != nil {
			return fmt.Errorf("read push ack: %w", err)
		}
		if kind != syncwire.FramePushAck {
			return fmt.Errorf("expected FramePushAck (%d), got %d", syncwire.FramePushAck, kind)
		}
		ackedData, ackedStatus, err := syncwire.DecodePushAck(payload)
		if err != nil {
			return fmt.Errorf("decode push ack: %w", err)
		}
		if err := db.SaveAck(ackedData, ackedStatus); err != nil {
			return fmt.Errorf("save ack: %w", err)
		}
		dataSeq = ackedData
		statusSeq = ackedStatus
		catchupBatches++
		catchupPoints += batchPoints
		catchupEvents += len(batch.StatusEvents)
	}
}

func acceptCommandStreams(session *yamux.Session) {
	defer func() { _ = session.Close() }()
	for {
		stream, err := session.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = stream.Close() }()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("Station command stream panicked", "panic", r)
				}
			}()
			kind, payload, rErr := syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
			if rErr != nil {
				return
			}
			if kind != syncwire.FrameCameraReq {
				slog.Warn("Unknown command frame kind", "kind", kind)
				return
			}
			var req syncwire.CameraReq
			if err := syncwire.DecodeJSON(payload, &req); err != nil {
				_ = syncwire.WriteFrame(stream, syncwire.FrameCameraResp, syncwire.EncodeCameraResp(nil, err.Error()))
				return
			}
			cam, ok := global.Config.Cameras.List[req.CameraName]
			if !ok {
				_ = syncwire.WriteFrame(stream, syncwire.FrameCameraResp, syncwire.EncodeCameraResp(nil, "camera not configured: "+req.CameraName))
				return
			}
			bs, sErr := onvifSnapshot(cam.Snapshot, cam.Username, cam.Password)
			if sErr != nil {
				slog.Error("Camera snapshot failed", "camera_name", req.CameraName, "error", sErr)
				_ = syncwire.WriteFrame(stream, syncwire.FrameCameraResp, syncwire.EncodeCameraResp(nil, sErr.Error()))
				return
			}
			_ = syncwire.WriteFrame(stream, syncwire.FrameCameraResp, syncwire.EncodeCameraResp(bs, ""))
		}()
	}
}

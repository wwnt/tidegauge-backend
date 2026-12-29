package syncstation

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tide/internal/common"
	"tide/internal/syncwire"
	"tide/tide_server/db"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
)

// ErrStationNotConnected is returned when requesting a live camera snapshot for an offline station.
var ErrStationNotConnected = errors.New("station not connected")

const defaultHandshakeTimeout = 60 * time.Second

// InfoSyncer reconciles a connecting station's devices, items, and cameras.
type InfoSyncer interface {
	SyncStationInfo(stationID uuid.UUID, info common.StationInfoStruct) error
}

// IngestHints describes whether an ingested batch should be delayed for downstream v1
// subscribers or suppressed from live broadcasts as historical catch-up.
type IngestHints struct {
	Delayed        bool
	DataBackfill   bool
	StatusBackfill bool
}

// Notifier broadcasts newly committed points and status transitions to browsers / v1 relay / feed waiters.
type Notifier interface {
	OnIngest(res db.IngestResult, identifiers map[uuid.UUID]string, hints IngestHints)
	OnStatusCatchupDone(applied []db.InsertedStatusEvent, identifiers map[uuid.UUID]string)
}

func sortedItemStatuses(m map[string]db.InsertedStatusEvent) []db.InsertedStatusEvent {
	if len(m) == 0 {
		return nil
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]db.InsertedStatusEvent, 0, len(names))
	for _, k := range names {
		out = append(out, m[k])
	}
	return out
}

type stationConn struct {
	session      *yamux.Session
	remoteAddr   string
	done         chan struct{}
	markedNormal atomic.Bool
}

func (c *stationConn) requestSnapshot(cameraName string, timeout time.Duration) ([]byte, error) {
	stream, err := c.session.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()

	if timeout > 0 {
		_ = stream.SetDeadline(time.Now().Add(timeout))
	}

	if err := syncwire.WriteJSONFrame(stream, syncwire.FrameCameraReq, syncwire.CameraReq{
		CameraName: cameraName,
	}); err != nil {
		return nil, err
	}

	kind, payload, err := syncwire.ReadFrame(stream, syncwire.DefaultMaxFrameBytes)
	if err != nil {
		return nil, err
	}
	if kind != syncwire.FrameCameraResp {
		return nil, fmt.Errorf("unexpected camera response frame kind: %d", kind)
	}
	img, errMsg, err := syncwire.DecodeCameraResp(payload)
	if err != nil {
		return nil, err
	}
	if errMsg != "" {
		return nil, errors.New(errMsg)
	}
	if len(img) == 0 {
		return nil, errors.New("empty snapshot")
	}
	return img, nil
}

// Server accepts station HTTP-upgrade yamux sessions on POST /sync/station.
type Server struct {
	InfoSyncer       InfoSyncer
	Notifier         Notifier
	RemoteAddrFunc   func(*http.Request) string
	Logger           *slog.Logger
	HandshakeTimeout time.Duration
	MaxFrameBytes    int64

	reg sync.Map // map[uuid.UUID]*stationConn
}

func (s *Server) resolveRemoteAddr(r *http.Request) string {
	if s.RemoteAddrFunc != nil {
		if addr := strings.TrimSpace(s.RemoteAddrFunc(r)); addr != "" {
			return addr
		}
	}
	return r.RemoteAddr
}

func extractBearerToken(r *http.Request) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) < 7 || !strings.EqualFold(authz[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(authz[7:])
}

func verifySyncToken(expected, presented string) bool {
	if expected == "" {
		return true
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

// ServeHTTP upgrades the HTTP request to a raw connection, starts yamux, and serves the station.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	remoteAddr := s.resolveRemoteAddr(r)
	hdrID := strings.TrimSpace(r.Header.Get("X-Station-Identifier"))
	presentedToken := extractBearerToken(r)

	// Reject unknown stations or wrong tokens before hijacking when X-Station-Identifier is supplied.
	if hdrID != "" {
		_, expectedToken, err := db.GetLocalStationAuthByIdentifier(hdrID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				s.log().Warn("Rejected unknown station on upgrade", "identifier", hdrID, "remote", remoteAddr)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			s.log().Error("Failed to look up station on upgrade", "identifier", hdrID, "remote", remoteAddr, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if !verifySyncToken(expectedToken, presentedToken) {
			s.log().Warn("Rejected station with invalid sync token", "identifier", hdrID, "remote", remoteAddr)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	conn, err := syncwire.HijackUpgrade(w)
	if err != nil {
		s.log().Error("Failed to hijack station upgrade", "identifier", hdrID, "remote", remoteAddr, "error", err)
		return
	}
	defer func() { _ = conn.Close() }()

	cfg := yamux.DefaultConfig()
	cfg.KeepAliveInterval = 30 * time.Second
	cfg.ConnectionWriteTimeout = 30 * time.Second
	cfg.LogOutput = io.Discard

	session, err := yamux.Server(conn, cfg)
	if err != nil {
		s.log().Warn("Failed to create station yamux server", "identifier", hdrID, "remote", remoteAddr, "error", err)
		return
	}
	defer func() { _ = session.Close() }()

	acceptTimeout := s.HandshakeTimeout
	if acceptTimeout <= 0 {
		acceptTimeout = defaultHandshakeTimeout
	}
	acceptTimer := time.AfterFunc(acceptTimeout, func() { _ = session.Close() })
	stream, err := session.Accept()
	acceptTimer.Stop()
	if err != nil {
		s.log().Warn("Station yamux accept failed", "identifier", hdrID, "remote", remoteAddr, "error", err)
		return
	}
	defer func() { _ = stream.Close() }()

	started := time.Now()
	identifier, err := s.handleSession(r.Context(), session, stream, remoteAddr, hdrID, presentedToken)
	if err != nil {
		if identifier == "" {
			identifier = hdrID
		}
		s.log().Warn("Station session ended with error",
			"identifier", identifier,
			"remote", remoteAddr,
			"duration", time.Since(started).Round(time.Millisecond),
			"error", err,
		)
	}
}

// HandleSession executes the station handshake and batch-ack upload loop on an established yamux session.
func (s *Server) HandleSession(ctx context.Context, session *yamux.Session, stream net.Conn, remoteAddr string) error {
	_, err := s.handleSession(ctx, session, stream, remoteAddr, "", "")
	return err
}

func (s *Server) handleSession(
	ctx context.Context,
	session *yamux.Session,
	stream net.Conn,
	remoteAddr string,
	expectedIdentifier string,
	presentedToken string,
) (string, error) {
	if s.InfoSyncer == nil || s.Notifier == nil {
		return "", errors.New("syncstation: missing deps")
	}
	started := time.Now()
	handshakeTimeout := s.HandshakeTimeout
	if handshakeTimeout <= 0 {
		handshakeTimeout = defaultHandshakeTimeout
	}
	maxBytes := s.MaxFrameBytes
	if maxBytes <= 0 {
		maxBytes = syncwire.DefaultMaxFrameBytes
	}

	_ = stream.SetReadDeadline(time.Now().Add(handshakeTimeout))

	kind, payload, err := syncwire.ReadFrame(stream, maxBytes)
	if err != nil {
		return "", err
	}
	if kind != syncwire.FrameHello {
		return "", fmt.Errorf("expected FrameHello (%d), got %d", syncwire.FrameHello, kind)
	}
	var hello syncwire.Hello
	if err := syncwire.DecodeJSON(payload, &hello); err != nil {
		return "", fmt.Errorf("decode hello: %w", err)
	}
	if strings.TrimSpace(hello.Identifier) == "" || len(hello.Devices) == 0 {
		return hello.Identifier, errors.New("invalid hello identifier or empty devices")
	}
	if expectedIdentifier != "" && hello.Identifier != expectedIdentifier {
		return hello.Identifier, fmt.Errorf("hello identifier %q does not match header %q", hello.Identifier, expectedIdentifier)
	}
	clientLogID, err := uuid.Parse(hello.ClientLogID)
	if err != nil || clientLogID == uuid.Nil {
		return hello.Identifier, errors.New("invalid client_log_id")
	}

	stationID, expectedToken, err := db.GetLocalStationAuthByIdentifier(hello.Identifier)
	if err != nil {
		return hello.Identifier, fmt.Errorf("unknown station %q: %w", hello.Identifier, err)
	}
	if !verifySyncToken(expectedToken, presentedToken) {
		return hello.Identifier, errors.New("invalid sync token")
	}

	sc := &stationConn{
		session:    session,
		remoteAddr: remoteAddr,
		done:       make(chan struct{}),
	}
	defer close(sc.done)

	var replacedNormal bool
	if prevVal, loaded := s.reg.Swap(stationID, sc); loaded {
		prev := prevVal.(*stationConn)
		s.log().Warn("Replacing active station session",
			"identifier", hello.Identifier,
			"old_remote", prev.remoteAddr,
			"new_remote", remoteAddr,
		)
		_ = prev.session.Close()
		select {
		case <-prev.done:
		case <-time.After(5 * time.Second):
		}
		replacedNormal = prev.markedNormal.Load()
		if replacedNormal {
			// Carry forward online ownership immediately so a third concurrent connection
			// replacing sc before handshake finishes still knows the station is Normal.
			sc.markedNormal.Store(true)
		}
	}

	identifiers := map[uuid.UUID]string{stationID: hello.Identifier}
	var (
		dataCatchingUp         bool
		statusCatchingUp       bool
		statusCatchupHadEvents bool
		pendingStatuses        = make(map[string]db.InsertedStatusEvent)
	)
	flushStatusCatchup := func() {
		if statusCatchupHadEvents {
			s.Notifier.OnStatusCatchupDone(sortedItemStatuses(pendingStatuses), identifiers)
		}
		statusCatchupHadEvents = false
		clear(pendingStatuses)
	}
	defer func() {
		// Flush any partial status catch-up before recording station disconnect so browsers
		// do not miss intermediate item status updates if the link dropped mid-backfill.
		flushStatusCatchup()
		if s.reg.CompareAndDelete(stationID, sc) {
			if sc.markedNormal.Load() || replacedNormal {
				res, dErr := db.Ingest(nil, []db.IngestStatusEvent{{
					StationID: stationID,
					ItemName:  "",
					ChangedAt: time.Now().UTC().Truncate(time.Millisecond),
					Status:    common.Disconnected,
				}}, nil, nil)
				if dErr != nil {
					s.log().Error("Failed to record station disconnect",
						"identifier", hello.Identifier, "remote", remoteAddr, "error", dErr)
				} else {
					s.Notifier.OnIngest(res, identifiers, IngestHints{})
				}
				s.log().Info("Station disconnected",
					"identifier", hello.Identifier,
					"remote", remoteAddr,
					"duration", time.Since(started).Round(time.Millisecond),
				)
			}
		} else {
			s.log().Info("Replaced station session closed",
				"identifier", hello.Identifier,
				"remote", remoteAddr,
				"duration", time.Since(started).Round(time.Millisecond),
			)
		}
	}()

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

	if err := db.EditStationNotSync(stationID, remoteAddr); err != nil {
		return hello.Identifier, fmt.Errorf("update station ip: %w", err)
	}

	stationInfo := common.StationInfoStruct{
		Identifier: hello.Identifier,
		Devices:    hello.Devices,
		Cameras:    hello.Cameras,
	}
	if err := s.InfoSyncer.SyncStationInfo(stationID, stationInfo); err != nil {
		return hello.Identifier, err
	}

	if !replacedNormal {
		onRes, err := db.Ingest(nil, []db.IngestStatusEvent{{
			StationID: stationID,
			ItemName:  "",
			ChangedAt: time.Now().UTC().Truncate(time.Millisecond),
			Status:    common.Normal,
		}}, nil, nil)
		if err != nil {
			return hello.Identifier, err
		}
		s.Notifier.OnIngest(onRes, identifiers, IngestHints{})
	}
	sc.markedNormal.Store(true)

	syncState, err := db.GetSyncState()
	if err != nil {
		return hello.Identifier, fmt.Errorf("get sync_state: %w", err)
	}
	storedClientLogID, ackedDataSeq, ackedStatusSeq, err := db.GetStationCursor(stationID)
	if err != nil {
		return hello.Identifier, fmt.Errorf("get station cursor: %w", err)
	}

	// Reset watermarks if either side rebuilt its SQLite/Postgres database so replay begins cleanly.
	if storedClientLogID != clientLogID || hello.ServerLogID != syncState.LogID.String() {
		s.log().Warn("Resetting station sync cursor",
			"identifier", hello.Identifier,
			"old_client_log_id", storedClientLogID,
			"new_client_log_id", clientLogID,
			"hello_server_log_id", hello.ServerLogID,
			"server_log_id", syncState.LogID,
		)
		if err := db.ResetStationCursor(stationID, clientLogID); err != nil {
			return hello.Identifier, fmt.Errorf("reset station cursor: %w", err)
		}
		ackedDataSeq = 0
		ackedStatusSeq = 0
	}

	if err := syncwire.WriteJSONFrame(stream, syncwire.FrameHelloAck, syncwire.HelloAck{
		ServerLogID:    syncState.LogID.String(),
		AckedDataSeq:   ackedDataSeq,
		AckedStatusSeq: ackedStatusSeq,
	}); err != nil {
		return hello.Identifier, err
	}
	_ = stream.SetReadDeadline(time.Time{})

	s.log().Info("Station connected",
		"identifier", hello.Identifier,
		"remote", remoteAddr,
		"acked_data_seq", ackedDataSeq,
		"acked_status_seq", ackedStatusSeq,
		"replaced", replacedNormal,
	)

	gpioSet := make(map[string]struct{}, len(hello.GPIOItems))
	for _, name := range hello.GPIOItems {
		gpioSet[name] = struct{}{}
	}

	for {
		kind, payload, err := syncwire.ReadFrame(stream, maxBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return hello.Identifier, nil
			}
			return hello.Identifier, err
		}
		if kind != syncwire.FramePushBatch {
			return hello.Identifier, fmt.Errorf("unexpected frame kind %d from station %s", kind, hello.Identifier)
		}
		batch, err := syncwire.DecodeBatch(payload)
		if err != nil {
			return hello.Identifier, fmt.Errorf("decode batch: %w", err)
		}

		points := make([]db.IngestPoint, 0)
		for _, col := range batch.Columns {
			_, isGPIO := gpioSet[col.ItemName]
			for i, ts := range col.Timestamps {
				points = append(points, db.IngestPoint{
					StationID:  stationID,
					ItemName:   col.ItemName,
					RecordedAt: time.UnixMilli(ts),
					Value:      col.Values[i],
					IsGPIO:     isGPIO,
				})
			}
		}

		events := make([]db.IngestStatusEvent, 0, len(batch.StatusEvents))
		for _, ev := range batch.StatusEvents {
			events = append(events, db.IngestStatusEvent{
				StationID: stationID,
				ItemName:  ev.ItemName,
				ChangedAt: time.UnixMilli(ev.ChangedAt),
				Status:    ev.Status,
				Detail:    ev.Detail,
			})
		}

		isDataBackfill := dataCatchingUp || batch.DataHasMore
		isStatusBackfill := statusCatchingUp || batch.StatusHasMore

		cursor := &db.StationCursorUpdate{
			StationID:      stationID,
			ClientLogID:    clientLogID,
			AckedDataSeq:   batch.DataMaxSeq,
			AckedStatusSeq: batch.StatusMaxSeq,
		}
		res, err := db.Ingest(points, events, cursor, nil)
		if err != nil {
			return hello.Identifier, fmt.Errorf("ingest batch: %w", err)
		}
		if isStatusBackfill {
			if len(res.StatusEvents) > 0 || len(res.AppliedStatuses) > 0 {
				statusCatchupHadEvents = true
			}
			for _, ev := range res.AppliedStatuses {
				pendingStatuses[ev.ItemName] = ev
			}
		}
		s.Notifier.OnIngest(res, identifiers, IngestHints{
			Delayed:        true,
			DataBackfill:   isDataBackfill,
			StatusBackfill: isStatusBackfill,
		})
		dataCatchingUp = batch.DataHasMore
		statusCatchingUp = batch.StatusHasMore
		if isStatusBackfill && !statusCatchingUp {
			flushStatusCatchup()
		}

		if err := syncwire.WriteFrame(stream, syncwire.FramePushAck, syncwire.EncodePushAck(batch.DataMaxSeq, batch.StatusMaxSeq)); err != nil {
			return hello.Identifier, err
		}
	}
}

// RequestSnapshot asks an online station to capture and return an ONVIF snapshot over a new yamux stream.
func (s *Server) RequestSnapshot(stationID uuid.UUID, cameraName string, timeout time.Duration) ([]byte, error) {
	if s == nil {
		return nil, ErrStationNotConnected
	}
	if strings.TrimSpace(cameraName) == "" {
		return nil, errors.New("empty camera name")
	}
	val, ok := s.reg.Load(stationID)
	if !ok {
		return nil, ErrStationNotConnected
	}
	return val.(*stationConn).requestSnapshot(cameraName, timeout)
}

// Disconnect closes any active session for stationID (used when deleting a local station).
func (s *Server) Disconnect(stationID uuid.UUID) bool {
	if s == nil {
		return false
	}
	val, ok := s.reg.Load(stationID)
	if !ok {
		return false
	}
	_ = val.(*stationConn).session.Close()
	return true
}

// CloseAll closes every active hijacked station session and waits for their
// serve loops to exit or ctx to expire.
func (s *Server) CloseAll(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var conns []*stationConn
	s.reg.Range(func(_, val any) bool {
		if sc, ok := val.(*stationConn); ok {
			conns = append(conns, sc)
			_ = sc.session.Close()
		}
		return true
	})
	for _, sc := range conns {
		if sc.done == nil {
			continue
		}
		select {
		case <-sc.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *Server) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

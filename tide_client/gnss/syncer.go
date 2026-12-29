package gnss

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"tide/internal/gnsssync"
)

const (
	defaultPollInterval = 5 * time.Minute
	defaultRinexVersion = "3.04"
	// Cross-continent 4G/satellite links with 350-500ms RTT and packet loss can
	// upload 2-3 MiB .T04 files at ~8-15 KiB/s (~3-5 minutes), so keep a generous cap.
	defaultUploadTimeout = 10 * time.Minute
	manifestTimeout      = 30 * time.Second
	confirmedRetainDays  = 7
)

var errReceiverScanning = errors.New("trimble receiver filesystem scan in progress")

// Config controls how Syncer pulls completed GNSS files from a Trimble receiver
// and uploads missing/mismatched files to tide_server over HTTPS.
type Config struct {
	ReceiverURL       string
	Username          string
	Password          string
	Session           string
	RinexVersion      string
	UploadRinex       bool
	UploadBaseURL     string
	StationIdentifier string
	UploadToken       string
	PollInterval      time.Duration
	// LookbackDays is deprecated and ignored: backfill start is now derived from the
	// server's latest stored date intersected with the days still present on the receiver.
	LookbackDays int
	MaxFileBytes int64
}

// Syncer performs stateless (zero local disk write) reconciliation between a local
// Trimble Alloy receiver and tide_server's GNSS manifest/upload API.
type Syncer struct {
	cfg         Config
	trimble     *TrimbleClient
	uploadHTTP  *http.Client
	logger      *slog.Logger
	now         func() time.Time
	confirmed   map[string]int64
	pendingDays map[string]bool
}

func newUploadHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		// Do not set ResponseHeaderTimeout: Linux TCP send buffers can accept an entire
		// 2-3 MiB .T04 PUT body immediately, starting ResponseHeaderTimeout before the slow
		// satellite/4G link finishes transmitting the bytes on the wire. Per-request context
		// timeouts (manifestTimeout / defaultUploadTimeout) bound each operation instead.
		IdleConnTimeout: 90 * time.Second,
	}
	return &http.Client{Transport: tr}
}

// NewSyncer validates cfg, applies defaults, and constructs a Syncer.
func NewSyncer(cfg Config, logger *slog.Logger) (*Syncer, error) {
	cfg.ReceiverURL = strings.TrimSpace(cfg.ReceiverURL)
	cfg.Session = strings.Trim(strings.TrimSpace(cfg.Session), "/")
	cfg.UploadBaseURL = strings.TrimSpace(cfg.UploadBaseURL)
	cfg.StationIdentifier = strings.TrimSpace(cfg.StationIdentifier)
	cfg.UploadToken = strings.TrimSpace(cfg.UploadToken)
	cfg.RinexVersion = strings.TrimSpace(cfg.RinexVersion)

	if cfg.ReceiverURL == "" {
		return nil, errors.New("gnss receiver url is required")
	}
	if !strings.Contains(cfg.ReceiverURL, "://") {
		return nil, errors.New("gnss receiver url must include scheme (e.g. http://192.168.1.106)")
	}
	if cfg.Session == "" || strings.Contains(cfg.Session, "/") || strings.Contains(cfg.Session, "..") {
		return nil, fmt.Errorf("invalid gnss receiver session %q", cfg.Session)
	}
	if cfg.UploadBaseURL == "" {
		return nil, errors.New("gnss upload_url (or top-level server) is required")
	}
	if cfg.StationIdentifier == "" {
		return nil, errors.New("gnss station_identifier (or top-level identifier) is required")
	}
	if cfg.UploadToken == "" {
		return nil, errors.New("gnss upload_token (or top-level token) is required")
	}
	if cfg.RinexVersion == "" {
		cfg.RinexVersion = defaultRinexVersion
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = gnsssync.DefaultMaxFileBytes
	}
	if logger == nil {
		logger = slog.Default()
	}

	trimble := &TrimbleClient{
		BaseURL:          cfg.ReceiverURL,
		Username:         cfg.Username,
		Password:         cfg.Password,
		Session:          cfg.Session,
		MaxDownloadBytes: cfg.MaxFileBytes,
		HTTP:             newReceiverHTTPClient(),
	}

	return &Syncer{
		cfg:         cfg,
		trimble:     trimble,
		uploadHTTP:  newUploadHTTPClient(),
		logger:      logger,
		now:         time.Now,
		confirmed:   make(map[string]int64),
		pendingDays: make(map[string]bool),
	}, nil
}

// Run performs an initial reconciliation against the server's latest stored date on
// startup and then polls the local receiver on cfg.PollInterval until ctx is canceled.
// Once caught up, routine polls send zero manifest requests and only upload newly
// finalized files; any transient error arms reconciliation on the next cycle.
func (s *Syncer) Run(ctx context.Context) {
	s.logger.Info("Starting GNSS HTTP sync loop",
		"receiver", s.cfg.ReceiverURL,
		"session", s.cfg.Session,
		"upload_url", s.cfg.UploadBaseURL,
		"station", s.cfg.StationIdentifier,
		"upload_rinex", s.cfg.UploadRinex,
		"poll_interval", s.cfg.PollInterval,
	)

	needReconcile := true

	runStep := func() {
		err := s.SyncOnce(ctx, needReconcile)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.logger.Warn("GNSS sync cycle finished with errors", "reconcile", needReconcile, "error", err)
			needReconcile = true
			return
		}
		needReconcile = false
	}

	runStep()

	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runStep()
		}
	}
}

// SyncOnce synchronizes finalized GNSS files from the local receiver to tide_server
// in chronological (oldest-first) order.
//
// When reconcile is true (startup or recovery after error), it probes the local
// receiver first, fetches the server's tail manifest (latest stored date plus the
// trailing 2 days of files), discovers all receiver day directories from that point
// onward (automatically skipping dates already rotated off the receiver when an outage
// exceeds receiver retention), and uploads missing or mismatched files.
//
// When reconcile is false (steady-state polling), it checks only the local receiver
// for yesterday, today, and any previously failed pending days, sending zero requests
// to the server when idle and uploading newly finalized files directly.
func (s *Syncer) SyncOnce(ctx context.Context, reconcile bool) error {
	nowUTC := s.now().UTC()
	today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)

	if reconcile {
		return s.reconcileOnce(ctx, today)
	}
	return s.routineOnce(ctx, today)
}

func (s *Syncer) reconcileOnce(ctx context.Context, today time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Probe the local receiver first so an offline or scanning receiver never
	// generates manifest traffic over cellular/satellite links.
	years, scanInProg, err := s.trimble.ListYears(ctx)
	if err != nil {
		s.logger.Warn("Failed listing GNSS session years on receiver", "error", err)
		return err
	}
	if scanInProg {
		s.logger.Warn("Receiver filesystem scan in progress, pausing GNSS sync cycle")
		return errReceiverScanning
	}
	if len(years) == 0 {
		clear(s.pendingDays)
		return nil
	}

	tailResp, err := s.fetchManifest(ctx, "", "")
	if err != nil {
		return fmt.Errorf("fetch gnss tail manifest: %w", err)
	}
	manifest := tailResp.Files

	var latestDay, tailFrom time.Time
	if tailResp.LatestDate != "" {
		latestDay, err = gnsssync.ParseDate(tailResp.LatestDate)
		if err != nil {
			return fmt.Errorf("parse server latest_date %q: %w", tailResp.LatestDate, err)
		}
		tailFrom = latestDay.AddDate(0, 0, -1)
	}

	queryMinDay := tailFrom
	if !queryMinDay.IsZero() {
		for pStr := range s.pendingDays {
			if pDay, parseErr := gnsssync.ParseDate(pStr); parseErr == nil && pDay.Before(queryMinDay) {
				queryMinDay = pDay
			}
		}
	}

	availDays, scanInProg, err := s.trimble.ListDaysFromYears(ctx, years, queryMinDay)
	if err != nil {
		s.logger.Warn("Failed discovering GNSS day directories on receiver", "error", err)
		return err
	}
	if scanInProg {
		s.logger.Warn("Receiver filesystem scan in progress, pausing GNSS sync cycle")
		return errReceiverScanning
	}
	if len(availDays) == 0 {
		clear(s.pendingDays)
		return nil
	}

	if !latestDay.IsZero() && availDays[0].After(latestDay.AddDate(0, 0, 1)) {
		s.logger.Info("GNSS outage exceeded receiver retention; resuming from oldest available day on receiver",
			"server_latest", tailResp.LatestDate,
			"receiver_oldest", availDays[0].Format(gnsssync.DateLayout),
		)
	}

	availSet := make(map[string]bool, len(availDays))
	for _, d := range availDays {
		availSet[d.Format(gnsssync.DateLayout)] = true
	}
	// Drop pending days that have already been rotated off the receiver.
	for pStr := range s.pendingDays {
		if !availSet[pStr] {
			delete(s.pendingDays, pStr)
		}
	}

	var days []time.Time
	var olderPending []time.Time
	for _, d := range availDays {
		dayStr := d.Format(gnsssync.DateLayout)
		if !tailFrom.IsZero() && d.Before(tailFrom) {
			if s.pendingDays[dayStr] {
				days = append(days, d)
				olderPending = append(olderPending, d)
			}
			continue
		}
		days = append(days, d)
	}

	if len(olderPending) > 0 {
		if err := s.mergeManifestForDays(ctx, olderPending, manifest); err != nil {
			return err
		}
	}

	if !tailFrom.IsZero() {
		s.replaceConfirmedRange(tailFrom.Format(gnsssync.DateLayout), latestDay.Format(gnsssync.DateLayout), manifest)
	} else {
		s.replaceConfirmedRange("", "", manifest)
	}

	uploaded, firstErr := s.syncDays(ctx, days, manifest)
	s.pruneConfirmed(today.AddDate(0, 0, -confirmedRetainDays))

	if uploaded > 0 {
		s.logger.Info("GNSS reconcile cycle uploaded files",
			"uploaded", uploaded,
			"from", days[0].Format(gnsssync.DateLayout),
			"to", days[len(days)-1].Format(gnsssync.DateLayout),
		)
	}
	return firstErr
}

func (s *Syncer) routineOnce(ctx context.Context, today time.Time) error {
	yesterday := today.AddDate(0, 0, -1)
	dayMap := map[string]time.Time{
		yesterday.Format(gnsssync.DateLayout): yesterday,
		today.Format(gnsssync.DateLayout):     today,
	}
	for pStr := range s.pendingDays {
		if pDay, err := gnsssync.ParseDate(pStr); err == nil {
			dayMap[pStr] = pDay
		} else {
			delete(s.pendingDays, pStr)
		}
	}

	days := make([]time.Time, 0, len(dayMap))
	for _, d := range dayMap {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })

	uploaded, firstErr := s.syncDays(ctx, days, s.confirmed)
	s.pruneConfirmed(today.AddDate(0, 0, -confirmedRetainDays))

	if uploaded > 0 {
		s.logger.Info("GNSS routine cycle uploaded files",
			"uploaded", uploaded,
			"from", days[0].Format(gnsssync.DateLayout),
			"to", days[len(days)-1].Format(gnsssync.DateLayout),
		)
	}
	return firstErr
}

func (s *Syncer) syncDays(ctx context.Context, days []time.Time, known map[string]int64) (int, error) {
	var firstErr error
	uploaded := 0

	for _, day := range days {
		if ctx.Err() != nil {
			return uploaded, ctx.Err()
		}
		dayStr := day.Format(gnsssync.DateLayout)

		entries, scanInProg, listErr := s.trimble.ListDay(ctx, day)
		if listErr != nil {
			s.logger.Warn("Failed listing GNSS day on receiver", "date", dayStr, "error", listErr)
			s.pendingDays[dayStr] = true
			if firstErr == nil {
				firstErr = listErr
			}
			continue
		}
		if scanInProg {
			s.logger.Warn("Receiver filesystem scan in progress, pausing GNSS sync cycle", "date", dayStr)
			return uploaded, errReceiverScanning
		}

		dayOK := true
		for _, entry := range entries {
			if ctx.Err() != nil {
				return uploaded, ctx.Err()
			}

			t04Key := gnsssync.ManifestKey(dayStr, entry.Name)
			if known[t04Key] != entry.Size {
				if syncErr := s.syncOneFile(ctx, dayStr, entry.Name, "application/octet-stream", "T04", known, func(ctx context.Context) ([]byte, error) {
					return s.trimble.DownloadT04(ctx, day, entry)
				}); syncErr != nil {
					dayOK = false
					if firstErr == nil {
						firstErr = syncErr
					}
					continue
				}
				uploaded++
			}

			if s.cfg.UploadRinex {
				zipName := strings.TrimSuffix(entry.Name, ".T04") + ".zip"
				zipKey := gnsssync.ManifestKey(dayStr, zipName)
				if known[zipKey] <= 0 {
					if syncErr := s.syncOneFile(ctx, dayStr, zipName, "application/zip", "RINEX zip", known, func(ctx context.Context) ([]byte, error) {
						return s.trimble.DownloadRinexZip(ctx, day, entry.Name, s.cfg.RinexVersion)
					}); syncErr != nil {
						dayOK = false
						if firstErr == nil {
							firstErr = syncErr
						}
						continue
					}
					uploaded++
				}
			}
		}

		if dayOK {
			delete(s.pendingDays, dayStr)
		} else {
			s.pendingDays[dayStr] = true
		}
	}
	return uploaded, firstErr
}

// mergeManifestForDays fetches explicit server manifests covering the sorted days
// slice in chunks of at most gnsssync.MaxManifestDays and merges them into dst.
func (s *Syncer) mergeManifestForDays(ctx context.Context, days []time.Time, dst map[string]int64) error {
	i := 0
	for i < len(days) {
		start := days[i]
		limit := start.AddDate(0, 0, gnsssync.MaxManifestDays-1)
		end := start
		j := i + 1
		for j < len(days) && !days[j].After(limit) {
			end = days[j]
			j++
		}
		fromStr := start.Format(gnsssync.DateLayout)
		toStr := end.Format(gnsssync.DateLayout)
		resp, err := s.fetchManifest(ctx, fromStr, toStr)
		if err != nil {
			return fmt.Errorf("fetch gnss manifest %s..%s: %w", fromStr, toStr, err)
		}
		for k, v := range resp.Files {
			dst[k] = v
		}
		s.replaceConfirmedRange(fromStr, toStr, resp.Files)
		i = j
	}
	return nil
}

func (s *Syncer) replaceConfirmedRange(fromStr, toStr string, manifest map[string]int64) {
	if fromStr != "" && toStr != "" {
		for key := range s.confirmed {
			dayStr, _, ok := strings.Cut(key, "/")
			if !ok || dayStr < fromStr || dayStr > toStr {
				continue
			}
			curSize, stillPresent := manifest[key]
			if !stillPresent || curSize <= 0 {
				delete(s.confirmed, key)
			}
		}
	}
	for key, size := range manifest {
		if size > 0 {
			s.confirmed[key] = size
		}
	}
}

func (s *Syncer) syncOneFile(
	ctx context.Context,
	dayStr, name, contentType, label string,
	known map[string]int64,
	download func(context.Context) ([]byte, error),
) error {
	data, dlErr := download(ctx)
	if dlErr != nil {
		s.logger.Warn("Failed downloading "+label+" from receiver", "date", dayStr, "file", name, "error", dlErr)
		return dlErr
	}
	if upErr := s.uploadFile(ctx, dayStr, name, contentType, data); upErr != nil {
		s.logger.Warn("Failed uploading "+label+" to server", "date", dayStr, "file", name, "error", upErr)
		return upErr
	}
	key := gnsssync.ManifestKey(dayStr, name)
	size := int64(len(data))
	known[key] = size
	s.confirmed[key] = size
	s.logger.Info("Uploaded GNSS "+label, "date", dayStr, "file", name, "size", size)
	return nil
}

func (s *Syncer) pruneConfirmed(cutoff time.Time) {
	cutoffStr := cutoff.Format(gnsssync.DateLayout)
	for key := range s.confirmed {
		dayStr, _, ok := strings.Cut(key, "/")
		if !ok || (dayStr < cutoffStr && !s.pendingDays[dayStr]) {
			delete(s.confirmed, key)
		}
	}
}

func (s *Syncer) fetchManifest(ctx context.Context, fromDate, toDate string) (gnsssync.ManifestResponse, error) {
	reqCtx, cancel := context.WithTimeout(ctx, manifestTimeout)
	defer cancel()

	endpoint, err := gnsssync.ManifestURL(s.cfg.UploadBaseURL, fromDate, toDate)
	if err != nil {
		return gnsssync.ManifestResponse{}, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return gnsssync.ManifestResponse{}, err
	}
	req.Header.Set(gnsssync.HeaderStationIdentifier, s.cfg.StationIdentifier)
	req.Header.Set("Authorization", "Bearer "+s.cfg.UploadToken)

	resp, err := s.uploadHTTP.Do(req)
	if err != nil {
		return gnsssync.ManifestResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return gnsssync.ManifestResponse{}, fmt.Errorf("manifest status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out gnsssync.ManifestResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil {
		return gnsssync.ManifestResponse{}, fmt.Errorf("decode manifest: %w", err)
	}
	if out.Files == nil {
		out.Files = make(map[string]int64)
	}
	return out, nil
}

func (s *Syncer) uploadFile(ctx context.Context, dateStr, name, contentType string, data []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, defaultUploadTimeout)
	defer cancel()

	endpoint, err := gnsssync.UploadURL(s.cfg.UploadBaseURL, dateStr, name)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(gnsssync.HeaderStationIdentifier, s.cfg.StationIdentifier)
	req.Header.Set("Authorization", "Bearer "+s.cfg.UploadToken)
	req.Header.Set(gnsssync.HeaderContentSHA256, shaHex)

	resp, err := s.uploadHTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("upload %s status %d: %s", name, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

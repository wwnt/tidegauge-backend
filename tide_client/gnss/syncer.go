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
	"strings"
	"time"

	"tide/internal/gnsssync"
)

const (
	defaultPollInterval  = 5 * time.Minute
	defaultLookbackDays  = 30
	defaultRinexVersion  = "3.04"
	defaultDeepSyncEvery = 24 * time.Hour
	// Cross-continent 4G/satellite links with 350-500ms RTT and packet loss can
	// upload 2-3 MiB .T04 files at ~8-15 KiB/s (~3-5 minutes), so keep a generous cap.
	defaultUploadTimeout = 10 * time.Minute
	manifestTimeout      = 30 * time.Second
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
	LookbackDays      int
	MaxFileBytes      int64
}

// Syncer performs stateless (zero local disk write) reconciliation between a local
// Trimble Alloy receiver and tide_server's GNSS manifest/upload API.
type Syncer struct {
	cfg           Config
	trimble       *TrimbleClient
	uploadHTTP    *http.Client
	logger        *slog.Logger
	now           func() time.Time
	completedDays map[string]bool
}

func newUploadHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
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
	if cfg.LookbackDays <= 0 {
		cfg.LookbackDays = defaultLookbackDays
	}
	if cfg.LookbackDays > gnsssync.MaxManifestDays {
		cfg.LookbackDays = gnsssync.MaxManifestDays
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
		cfg:           cfg,
		trimble:       trimble,
		uploadHTTP:    newUploadHTTPClient(),
		logger:        logger,
		now:           time.Now,
		completedDays: make(map[string]bool),
	}, nil
}

// Run executes an initial deep reconciliation on startup and then polls on cfg.PollInterval
// until ctx is canceled.
func (s *Syncer) Run(ctx context.Context) {
	s.logger.Info("Starting GNSS HTTP sync loop",
		"receiver", s.cfg.ReceiverURL,
		"session", s.cfg.Session,
		"upload_url", s.cfg.UploadBaseURL,
		"station", s.cfg.StationIdentifier,
		"upload_rinex", s.cfg.UploadRinex,
		"poll_interval", s.cfg.PollInterval,
		"lookback_days", s.cfg.LookbackDays,
	)

	lastDeep := time.Time{}
	needDeep := true

	runStep := func() {
		deep := needDeep || lastDeep.IsZero() || s.now().Sub(lastDeep) >= defaultDeepSyncEvery
		err := s.SyncOnce(ctx, deep)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.logger.Warn("GNSS sync cycle finished with errors", "deep", deep, "error", err)
			// Keep deep backfill armed so prolonged server/receiver outages self-heal once recovered.
			needDeep = true
			return
		}
		if deep {
			lastDeep = s.now()
			needDeep = false
		}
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

// SyncOnce reconciles the receiver against the server manifest for either the recent
// 2-day window (today + yesterday UTC) or the full lookback_days window when deep is true.
func (s *Syncer) SyncOnce(ctx context.Context, deep bool) error {
	nowUTC := s.now().UTC()
	today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	yesterday := today.AddDate(0, 0, -1)

	days := 2
	if deep && s.cfg.LookbackDays > days {
		days = s.cfg.LookbackDays
	}
	fromDay := today.AddDate(0, 0, -(days - 1))
	fromStr := fromDay.Format(gnsssync.DateLayout)
	toStr := today.Format(gnsssync.DateLayout)

	manifest, err := s.fetchManifest(ctx, fromStr, toStr)
	if err != nil {
		return fmt.Errorf("fetch gnss manifest: %w", err)
	}

	var firstErr error
	uploaded := 0

	// Process newest days first so recent hours arrive before historical backfill.
	for day := today; !day.Before(fromDay); day = day.AddDate(0, 0, -1) {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		dayStr := day.Format(gnsssync.DateLayout)
		isStablePastDay := day.Before(yesterday)
		if isStablePastDay && s.completedDays[dayStr] {
			continue
		}

		entries, scanInProg, listErr := s.trimble.ListDay(ctx, day)
		if listErr != nil {
			s.logger.Warn("Failed listing GNSS day on receiver", "date", dayStr, "error", listErr)
			if firstErr == nil {
				firstErr = listErr
			}
			continue
		}
		if scanInProg {
			s.logger.Warn("Receiver filesystem scan in progress, pausing GNSS sync cycle", "date", dayStr)
			return errReceiverScanning
		}

		dayOK := true
		for _, entry := range entries {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			t04Key := gnsssync.ManifestKey(dayStr, entry.Name)
			if manifest[t04Key] != entry.Size {
				data, dlErr := s.trimble.DownloadT04(ctx, day, entry)
				if dlErr != nil {
					s.logger.Warn("Failed downloading T04 from receiver", "date", dayStr, "file", entry.Name, "error", dlErr)
					dayOK = false
					if firstErr == nil {
						firstErr = dlErr
					}
					continue
				}
				if upErr := s.uploadFile(ctx, dayStr, entry.Name, "application/octet-stream", data); upErr != nil {
					s.logger.Warn("Failed uploading T04 to server", "date", dayStr, "file", entry.Name, "error", upErr)
					dayOK = false
					if firstErr == nil {
						firstErr = upErr
					}
					continue
				}
				manifest[t04Key] = int64(len(data))
				uploaded++
				s.logger.Info("Uploaded GNSS T04", "date", dayStr, "file", entry.Name, "size", len(data))
			}

			if s.cfg.UploadRinex {
				zipName := strings.TrimSuffix(entry.Name, ".T04") + ".zip"
				zipKey := gnsssync.ManifestKey(dayStr, zipName)
				if manifest[zipKey] <= 0 {
					zdata, dlErr := s.trimble.DownloadRinexZip(ctx, day, entry.Name, s.cfg.RinexVersion)
					if dlErr != nil {
						s.logger.Warn("Failed downloading RINEX zip from receiver", "date", dayStr, "file", zipName, "error", dlErr)
						dayOK = false
						if firstErr == nil {
							firstErr = dlErr
						}
						continue
					}
					if upErr := s.uploadFile(ctx, dayStr, zipName, "application/zip", zdata); upErr != nil {
						s.logger.Warn("Failed uploading RINEX zip to server", "date", dayStr, "file", zipName, "error", upErr)
						dayOK = false
						if firstErr == nil {
							firstErr = upErr
						}
						continue
					}
					manifest[zipKey] = int64(len(zdata))
					uploaded++
					s.logger.Info("Uploaded GNSS RINEX zip", "date", dayStr, "file", zipName, "size", len(zdata))
				}
			}
		}

		if isStablePastDay && dayOK {
			s.completedDays[dayStr] = true
		}
	}

	s.pruneCompletedCache(today.AddDate(0, 0, -(s.cfg.LookbackDays + 7)))

	if uploaded > 0 {
		s.logger.Info("GNSS sync cycle uploaded files", "deep", deep, "uploaded", uploaded, "from", fromStr, "to", toStr)
	}
	return firstErr
}

func (s *Syncer) pruneCompletedCache(cutoff time.Time) {
	cutoffStr := cutoff.Format(gnsssync.DateLayout)
	for dayStr := range s.completedDays {
		if dayStr < cutoffStr {
			delete(s.completedDays, dayStr)
		}
	}
}

func (s *Syncer) fetchManifest(ctx context.Context, fromDate, toDate string) (map[string]int64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, manifestTimeout)
	defer cancel()

	endpoint, err := gnsssync.ManifestURL(s.cfg.UploadBaseURL, fromDate, toDate)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(gnsssync.HeaderStationIdentifier, s.cfg.StationIdentifier)
	req.Header.Set("Authorization", "Bearer "+s.cfg.UploadToken)

	resp, err := s.uploadHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("manifest status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out gnsssync.ManifestResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if out.Files == nil {
		out.Files = make(map[string]int64)
	}
	return out.Files, nil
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

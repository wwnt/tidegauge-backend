package gnsssync

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	shared "tide/internal/gnsssync"
)

// StationPolicy defines the storage subdirectory and optional dedicated bearer token
// for a station allowed to upload GNSS files.
type StationPolicy struct {
	Dir   string
	Token string
}

// LocalTokenLookup resolves a local station's sync_token from the database when
// StationPolicy.Token is left empty.
type LocalTokenLookup func(identifier string) (expectedToken string, found bool, err error)

// Server handles GNSS manifest queries and atomic verified file uploads.
type Server struct {
	StorageRoot      string
	MaxFileBytes     int64
	Stations         map[string]StationPolicy
	LookupLocalToken LocalTokenLookup
	Logger           *slog.Logger
	Now              func() time.Time
}

// Enabled reports whether GNSS storage is configured on this server.
func (s *Server) Enabled() bool {
	return s != nil && strings.TrimSpace(s.StorageRoot) != ""
}

func (s *Server) logger() *slog.Logger {
	if s != nil && s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Server) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) maxFileBytes() int64 {
	if s != nil && s.MaxFileBytes > 0 {
		return s.MaxFileBytes
	}
	return shared.DefaultMaxFileBytes
}

func parseBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < len("Bearer ") {
		return ""
	}
	if !strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[len("Bearer "):])
}

func (s *Server) authenticate(r *http.Request) (stationID, stationDir string, statusCode int) {
	if !s.Enabled() {
		return "", "", http.StatusServiceUnavailable
	}
	id := strings.TrimSpace(r.Header.Get(shared.HeaderStationIdentifier))
	if id == "" {
		return "", "", http.StatusUnauthorized
	}
	policy, ok := s.Stations[id]
	if !ok {
		return "", "", http.StatusUnauthorized
	}
	dir := strings.TrimSpace(policy.Dir)
	if err := shared.ValidateStationDir(dir); err != nil {
		s.logger().Error("Invalid configured GNSS station directory", "station", id, "dir", policy.Dir, "error", err)
		return "", "", http.StatusInternalServerError
	}

	expectedToken := strings.TrimSpace(policy.Token)
	if expectedToken == "" && s.LookupLocalToken != nil {
		tok, found, err := s.LookupLocalToken(id)
		if err != nil {
			s.logger().Error("Failed to look up local station token for GNSS upload", "station", id, "error", err)
			return "", "", http.StatusInternalServerError
		}
		if found {
			expectedToken = strings.TrimSpace(tok)
		}
	}
	// Fail closed: GNSS upload always requires a non-empty token.
	if expectedToken == "" {
		s.logger().Warn("GNSS upload rejected because station has no configured token", "station", id)
		return "", "", http.StatusUnauthorized
	}

	presented := parseBearerToken(r)
	if len(presented) == 0 || subtle.ConstantTimeCompare([]byte(expectedToken), []byte(presented)) != 1 {
		return "", "", http.StatusUnauthorized
	}
	return id, dir, 0
}

// ManifestHandler serves GET /sync/gnss/manifest.
// When from and to query parameters are both omitted (tail mode), it locates the
// station's newest stored UTC day and returns LatestDate along with the trailing
// 2 days of files ([latest-1, latest]). Otherwise both from and to (YYYY-MM-DD)
// are required.
func (s *Server) ManifestHandler(w http.ResponseWriter, r *http.Request) {
	stationID, stationDir, status := s.authenticate(r)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}

	fromStr := strings.TrimSpace(r.URL.Query().Get("from"))
	toStr := strings.TrimSpace(r.URL.Query().Get("to"))
	stationRoot := filepath.Join(s.StorageRoot, stationDir)

	var fromDay, toDay time.Time
	var latestDate string

	if fromStr == "" && toStr == "" {
		latestDay, found, err := s.findLatestDay(stationRoot)
		if err != nil {
			s.logger().Error("Failed to locate latest GNSS day", "station", stationID, "dir", stationRoot, "error", err)
			http.Error(w, "failed to read storage", http.StatusInternalServerError)
			return
		}
		if !found {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(shared.ManifestResponse{
				Station: stationID,
				Files:   make(map[string]int64),
			})
			return
		}
		latestDate = latestDay.Format(shared.DateLayout)
		fromDay = latestDay.AddDate(0, 0, -1)
		toDay = latestDay
		fromStr = fromDay.Format(shared.DateLayout)
		toStr = latestDate
	} else {
		var err error
		fromDay, err = shared.ParseDate(fromStr)
		if err != nil {
			http.Error(w, "invalid from date", http.StatusBadRequest)
			return
		}
		toDay, err = shared.ParseDate(toStr)
		if err != nil {
			http.Error(w, "invalid to date", http.StatusBadRequest)
			return
		}
		if toDay.Before(fromDay) {
			http.Error(w, "to date must be >= from date", http.StatusBadRequest)
			return
		}
		spanDays := int(toDay.Sub(fromDay)/(24*time.Hour)) + 1
		if spanDays > shared.MaxManifestDays {
			http.Error(w, "date range too large", http.StatusBadRequest)
			return
		}
	}

	files := make(map[string]int64)
	for d := fromDay; !d.After(toDay); d = d.AddDate(0, 0, 1) {
		dayDir := filepath.Join(stationRoot, filepath.FromSlash(shared.DayRelDir(d)))
		entries, err := os.ReadDir(dayDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			s.logger().Error("Failed to read GNSS day directory", "station", stationID, "dir", dayDir, "error", err)
			http.Error(w, "failed to read storage", http.StatusInternalServerError)
			return
		}
		dayStr := d.Format(shared.DateLayout)
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if shared.ValidateFilename(name) != nil {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				s.logger().Error("Failed to stat GNSS file", "station", stationID, "file", name, "error", err)
				http.Error(w, "failed to stat storage", http.StatusInternalServerError)
				return
			}
			if !info.Mode().IsRegular() {
				continue
			}
			files[shared.ManifestKey(dayStr, name)] = info.Size()
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(shared.ManifestResponse{
		Station:    stationID,
		From:       fromStr,
		To:         toStr,
		LatestDate: latestDate,
		Files:      files,
	})
}

func parseTwoDigits(s string) (int, bool) {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return 0, false
	}
	return int(s[0]-'0')*10 + int(s[1]-'0'), true
}

func (s *Server) findLatestDay(stationRoot string) (time.Time, bool, error) {
	yearEntries, err := os.ReadDir(stationRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}

	type numberedDir struct {
		num  int
		name string
	}
	var years []numberedDir
	for _, e := range yearEntries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "RefData.") {
			continue
		}
		yy, ok := parseTwoDigits(strings.TrimPrefix(name, "RefData."))
		if !ok {
			continue
		}
		years = append(years, numberedDir{num: 2000 + yy, name: name})
	}
	sort.Slice(years, func(i, j int) bool { return years[i].num > years[j].num })

	for _, y := range years {
		yearPath := filepath.Join(stationRoot, y.name)
		monthEntries, err := os.ReadDir(yearPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return time.Time{}, false, err
		}
		var months []numberedDir
		for _, e := range monthEntries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasPrefix(name, "Month.") {
				continue
			}
			m, ok := shared.ParseEnglishMonth(strings.TrimPrefix(name, "Month."))
			if !ok {
				continue
			}
			months = append(months, numberedDir{num: int(m), name: name})
		}
		sort.Slice(months, func(i, j int) bool { return months[i].num > months[j].num })

		for _, m := range months {
			monthPath := filepath.Join(yearPath, m.name)
			dayEntries, err := os.ReadDir(monthPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return time.Time{}, false, err
			}
			var days []numberedDir
			for _, e := range dayEntries {
				if !e.IsDir() {
					continue
				}
				name := e.Name()
				if !strings.HasPrefix(name, "Day.") {
					continue
				}
				d, ok := parseTwoDigits(strings.TrimPrefix(name, "Day."))
				if !ok || d < 1 || d > 31 {
					continue
				}
				cand := time.Date(y.num, time.Month(m.num), d, 0, 0, 0, 0, time.UTC)
				if cand.Year() != y.num || int(cand.Month()) != m.num || cand.Day() != d {
					continue
				}
				days = append(days, numberedDir{num: d, name: name})
			}
			sort.Slice(days, func(i, j int) bool { return days[i].num > days[j].num })

			for _, d := range days {
				dayPath := filepath.Join(monthPath, d.name)
				hasFile, err := dayDirHasValidFile(dayPath)
				if err != nil {
					return time.Time{}, false, err
				}
				if hasFile {
					return time.Date(y.num, time.Month(m.num), d.num, 0, 0, 0, 0, time.UTC), true, nil
				}
			}
		}
	}
	return time.Time{}, false, nil
}

func dayDirHasValidFile(dayDir string) (bool, error) {
	entries, err := os.ReadDir(dayDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if shared.ValidateFilename(entry.Name()) != nil {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false, err
		}
		if info.Mode().IsRegular() {
			return true, nil
		}
	}
	return false, nil
}

// UploadHandler serves PUT /sync/gnss/file?date=YYYY-MM-DD&name=<filename>.
// Files are streamed to a sibling hidden temp file, verified for exact length,
// SHA-256 digest, and (for .zip) archive/CRC integrity, fsynced, and atomically renamed.
func (s *Server) UploadHandler(w http.ResponseWriter, r *http.Request) {
	stationID, stationDir, status := s.authenticate(r)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}

	dateStr := strings.TrimSpace(r.URL.Query().Get("date"))
	day, err := shared.ParseDate(dateStr)
	if err != nil {
		http.Error(w, "invalid date", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if err := shared.ValidateFilename(name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	expectedSHA := strings.TrimSpace(r.Header.Get(shared.HeaderContentSHA256))
	if err := shared.ValidateSHA256Hex(expectedSHA); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	maxBytes := s.maxFileBytes()
	if r.ContentLength <= 0 {
		http.Error(w, "positive Content-Length is required", http.StatusLengthRequired)
		return
	}
	if r.ContentLength > maxBytes {
		http.Error(w, "file exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
		return
	}

	dayDir := filepath.Join(s.StorageRoot, stationDir, filepath.FromSlash(shared.DayRelDir(day)))
	if err := os.MkdirAll(dayDir, 0755); err != nil {
		s.logger().Error("Failed to create GNSS day directory", "station", stationID, "dir", dayDir, "error", err)
		http.Error(w, "failed to prepare storage", http.StatusInternalServerError)
		return
	}

	tmpFile, err := os.CreateTemp(dayDir, "."+name+".*.tmp")
	if err != nil {
		s.logger().Error("Failed to create GNSS temp file", "station", stationID, "dir", dayDir, "error", err)
		http.Error(w, "failed to create temp file", http.StatusInternalServerError)
		return
	}
	tmpPath := tmpFile.Name()
	keepTmp := false
	defer func() {
		if tmpFile != nil {
			_ = tmpFile.Close()
		}
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0644); err != nil {
		s.logger().Error("Failed to chmod GNSS temp file", "station", stationID, "path", tmpPath, "error", err)
		http.Error(w, "failed to prepare temp file", http.StatusInternalServerError)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), r.Body)
	if copyErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(copyErr, &maxErr) {
			http.Error(w, "file exceeds maximum allowed size", http.StatusRequestEntityTooLarge)
			return
		}
		s.logger().Warn("Failed reading GNSS upload body", "station", stationID, "name", name, "error", copyErr)
		http.Error(w, "incomplete upload body", http.StatusBadRequest)
		return
	}
	if written != r.ContentLength {
		http.Error(w, "content length mismatch", http.StatusBadRequest)
		return
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != expectedSHA {
		http.Error(w, "sha256 mismatch", http.StatusBadRequest)
		return
	}

	if strings.HasSuffix(name, ".zip") {
		if err := shared.ValidateZipReader(tmpFile, written); err != nil {
			http.Error(w, "invalid zip archive: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	if err := tmpFile.Sync(); err != nil {
		s.logger().Error("Failed to fsync GNSS temp file", "station", stationID, "path", tmpPath, "error", err)
		http.Error(w, "failed to persist file", http.StatusInternalServerError)
		return
	}
	if err := tmpFile.Close(); err != nil {
		tmpFile = nil
		s.logger().Error("Failed to close GNSS temp file", "station", stationID, "path", tmpPath, "error", err)
		http.Error(w, "failed to persist file", http.StatusInternalServerError)
		return
	}
	tmpFile = nil

	finalPath := filepath.Join(dayDir, name)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		s.logger().Error("Failed to rename GNSS file", "station", stationID, "src", tmpPath, "dst", finalPath, "error", err)
		http.Error(w, "failed to commit file", http.StatusInternalServerError)
		return
	}
	keepTmp = true

	if err := syncDir(dayDir); err != nil {
		s.logger().Warn("Failed to fsync GNSS day directory", "station", stationID, "dir", dayDir, "error", err)
	}

	s.logger().Info("Stored GNSS file",
		"station", stationID,
		"dir", stationDir,
		"date", dateStr,
		"name", name,
		"size", written,
		"sha256", actualSHA,
	)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(shared.UploadResponse{
		OK:     true,
		Date:   dateStr,
		Name:   name,
		Size:   written,
		SHA256: actualSHA,
	})
}

// CleanupStaleTempFiles removes hidden .*.tmp orphan upload files older than maxAge.
func (s *Server) CleanupStaleTempFiles(maxAge time.Duration) int {
	if !s.Enabled() {
		return 0
	}
	cutoff := s.now().Add(-maxAge)
	removed := 0
	_ = filepath.WalkDir(s.StorageRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".tmp") {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		if info.ModTime().Before(cutoff) {
			if rmErr := os.Remove(p); rmErr == nil {
				removed++
			}
		}
		return nil
	})
	return removed
}

// StartCleanupLoop removes stale upload temp files immediately and once per hour until ctx is done.
func (s *Server) StartCleanupLoop(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	if n := s.CleanupStaleTempFiles(time.Hour); n > 0 {
		s.logger().Info("Cleaned stale GNSS temp files on startup", "removed", n)
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n := s.CleanupStaleTempFiles(time.Hour); n > 0 {
				s.logger().Info("Cleaned stale GNSS temp files", "removed", n)
			}
		}
	}
}

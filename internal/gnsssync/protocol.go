package gnsssync

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	ManifestPath = "/sync/gnss/manifest"
	UploadPath   = "/sync/gnss/file"

	HeaderStationIdentifier = "X-Station-Identifier"
	HeaderContentSHA256     = "X-Content-SHA256"

	DateLayout = "2006-01-02"

	DefaultMaxFileBytes     int64 = 32 << 20  // 32 MiB
	maxZipUncompressedBytes int64 = 256 << 20 // 256 MiB zip-bomb safety cap
	MaxManifestDays               = 366
)

var englishMonths = [...]string{
	"Jan", "Feb", "Mar", "Apr", "May", "Jun",
	"Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
}

// ManifestResponse lists completed GNSS files stored on the server for a UTC date range.
// Keys in Files use the canonical format "<YYYY-MM-DD>/<filename>" mapped to byte size.
// LatestDate is populated by tail-mode queries (when from/to are omitted) and reports the
// newest UTC day with at least one stored GNSS file (empty when the station has no files).
type ManifestResponse struct {
	Station    string           `json:"station"`
	From       string           `json:"from,omitempty"`
	To         string           `json:"to,omitempty"`
	LatestDate string           `json:"latest_date,omitempty"`
	Files      map[string]int64 `json:"files"`
}

// UploadResponse is returned after a file is verified and atomically persisted on the server.
type UploadResponse struct {
	OK     bool   `json:"ok"`
	Date   string `json:"date"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ParseDate parses a strict YYYY-MM-DD UTC date string.
func ParseDate(s string) (time.Time, error) {
	if len(s) != len(DateLayout) {
		return time.Time{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", s)
	}
	t, err := time.ParseInLocation(DateLayout, s, time.UTC)
	if err != nil || t.Format(DateLayout) != s {
		return time.Time{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", s)
	}
	return t, nil
}

// DayRelDir returns the Trimble SFTP-compatible relative directory for a UTC day:
// e.g. 2026-12-02 -> "RefData.26/Month.Dec/Day.02".
func DayRelDir(day time.Time) string {
	d := day.UTC()
	return path.Join(
		fmt.Sprintf("RefData.%02d", d.Year()%100),
		"Month."+englishMonths[d.Month()-1],
		fmt.Sprintf("Day.%02d", d.Day()),
	)
}

// ParseEnglishMonth maps a 3-letter English month abbreviation ("Jan".."Dec")
// to its time.Month value.
func ParseEnglishMonth(abbr string) (time.Month, bool) {
	for i, name := range englishMonths {
		if name == abbr {
			return time.Month(i + 1), true
		}
	}
	return 0, false
}

// ManifestKey builds the canonical manifest map key "<YYYY-MM-DD>/<filename>".
func ManifestKey(dateStr, name string) string {
	return dateStr + "/" + name
}

// ValidateStationDir ensures a configured station storage subdir is a single safe path segment.
func ValidateStationDir(dir string) error {
	if dir == "" || len(dir) > 64 {
		return fmt.Errorf("invalid station dir %q", dir)
	}
	if dir == "." || dir == ".." || strings.HasPrefix(dir, ".") {
		return fmt.Errorf("invalid station dir %q", dir)
	}
	for i := 0; i < len(dir); i++ {
		c := dir[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("invalid character in station dir %q", dir)
		}
	}
	return nil
}

// ValidateFilename validates a completed GNSS basename (allowing .T04/.T02/.T01/.zip only,
// rejecting active .T0A/.T0B/.T0C files, hidden files, and path separators).
func ValidateFilename(name string) error {
	if name == "" || len(name) > 128 {
		return fmt.Errorf("invalid filename %q", name)
	}
	if strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid filename %q", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_'
		if !ok {
			return fmt.Errorf("invalid character in filename %q", name)
		}
	}
	switch {
	case strings.HasSuffix(name, ".T04"),
		strings.HasSuffix(name, ".T02"),
		strings.HasSuffix(name, ".T01"),
		strings.HasSuffix(name, ".zip"):
		return nil
	default:
		return fmt.Errorf("unsupported GNSS file extension in %q", name)
	}
}

// ValidateSHA256Hex verifies a lowercase 64-character hexadecimal SHA-256 digest.
func ValidateSHA256Hex(s string) error {
	if len(s) != 64 {
		return errors.New("sha256 must be 64 lowercase hex characters")
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return errors.New("sha256 must be 64 lowercase hex characters")
		}
	}
	return nil
}

// ValidateZipReader checks that a ZIP archive has a valid central directory,
// at least one entry, and passes decompression/CRC32 checks for every entry.
func ValidateZipReader(r io.ReaderAt, size int64) error {
	if size <= 0 {
		return errors.New("empty zip archive")
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	if len(zr.File) == 0 {
		return errors.New("zip archive has no entries")
	}
	var totalUncompressed int64
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", f.Name, err)
		}
		remaining := maxZipUncompressedBytes - totalUncompressed
		if remaining < 0 {
			_ = rc.Close()
			return errors.New("zip uncompressed size exceeds limit")
		}
		n, copyErr := io.Copy(io.Discard, io.LimitReader(rc, remaining+1))
		closeErr := rc.Close()
		if copyErr != nil {
			return fmt.Errorf("verify zip entry %q: %w", f.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close zip entry %q: %w", f.Name, closeErr)
		}
		totalUncompressed += n
		if totalUncompressed > maxZipUncompressedBytes {
			return errors.New("zip uncompressed size exceeds limit")
		}
	}
	return nil
}

func joinBaseURL(raw, endpoint string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return "", errors.New("empty url")
	}
	if !strings.Contains(addr, "://") {
		return "", errors.New("base url must include scheme (e.g. https://oceans.navi-tech.net/api)")
	}
	return strings.TrimRight(addr, "/") + endpoint, nil
}

// ManifestURL builds the GNSS manifest endpoint URL for [fromDate, toDate].
// When both fromDate and toDate are empty, it returns the tail-manifest URL
// (no query parameters), which returns the station's latest stored date and
// trailing 2 days of files.
func ManifestURL(baseURL, fromDate, toDate string) (string, error) {
	base, err := joinBaseURL(baseURL, ManifestPath)
	if err != nil {
		return "", err
	}
	if fromDate == "" && toDate == "" {
		return base, nil
	}
	q := url.Values{}
	q.Set("from", fromDate)
	q.Set("to", toDate)
	return base + "?" + q.Encode(), nil
}

// UploadURL builds the GNSS file upload endpoint URL for a UTC date and filename.
func UploadURL(baseURL, dateStr, name string) (string, error) {
	base, err := joinBaseURL(baseURL, UploadPath)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("date", dateStr)
	q.Set("name", name)
	return base + "?" + q.Encode(), nil
}

package gnss

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"tide/internal/gnsssync"
)

const (
	defaultListTimeout     = 30 * time.Second
	defaultDownloadTimeout = 120 * time.Second
	defaultRinexTimeout    = 180 * time.Second
)

// FileEntry represents a completed .T04 file reported by Trimble's fileManager.xml.
type FileEntry struct {
	Name    string
	Size    int64
	Created int64 // GPS epoch seconds (1980-01-06 00:00:00)
}

// TrimbleClient reads directory listings, raw .T04 files, and on-the-fly RINEX zips
// from a Trimble Alloy HTTP interface.
type TrimbleClient struct {
	BaseURL          string
	Username         string
	Password         string
	Session          string
	MaxDownloadBytes int64
	HTTP             *http.Client
}

type xmlDirectory struct {
	Path       string      `xml:"path"`
	ScanInProg int         `xml:"fScanInProg"`
	Subdirs    []xmlSubdir `xml:"subdir"`
	Files      []xmlFile   `xml:"file"`
}

type xmlSubdir struct {
	Name string `xml:"name"`
}

type xmlFile struct {
	Name    string `xml:"name"`
	Created int64  `xml:"created"`
	Size    int64  `xml:"size"`
}

func newReceiverHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy: nil, // Receiver is reached on the local LAN / router hairpin NAT.
		DialContext: (&net.Dialer{
			Timeout: 15 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: 60 * time.Second,
		// Embedded Trimble HTTP servers (TRMB/1.2..5.0) close connections on XML/.T04
		// and only advertise Keep-Alive on chunked RINEX; short connections avoid stale socket issues.
		DisableKeepAlives: true,
	}
	return &http.Client{Transport: tr}
}

func (c *TrimbleClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return newReceiverHTTPClient()
}

func (c *TrimbleClient) maxBytes() int64 {
	if c.MaxDownloadBytes > 0 {
		return c.MaxDownloadBytes
	}
	return gnsssync.DefaultMaxFileBytes
}

func (c *TrimbleClient) sessionPath() string {
	return "/Internal/" + c.Session
}

func (c *TrimbleClient) dayPath(day time.Time) string {
	d := day.UTC()
	return fmt.Sprintf("/Internal/%s/%04d/%02d/%02d", c.Session, d.Year(), d.Month(), d.Day())
}

func (c *TrimbleClient) newRequest(ctx context.Context, rawURL string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if c.Username != "" || c.Password != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
	return req, nil
}

func (c *TrimbleClient) listDirectory(ctx context.Context, dirPath string) (xmlDirectory, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultListTimeout)
	defer cancel()

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/xml/dynamic/fileManager.xml?listDirectory=" + url.QueryEscape(dirPath)
	req, err := c.newRequest(reqCtx, endpoint)
	if err != nil {
		return xmlDirectory{}, err
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return xmlDirectory{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return xmlDirectory{}, fmt.Errorf("trimble list %s: unexpected status %d", dirPath, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return xmlDirectory{}, fmt.Errorf("read trimble list %s: %w", dirPath, err)
	}

	var dir xmlDirectory
	if err := xml.Unmarshal(body, &dir); err != nil {
		return xmlDirectory{}, fmt.Errorf("parse trimble list %s: %w", dirPath, err)
	}
	return dir, nil
}

func parseFixedDigits(s string, width int) (int, bool) {
	if len(s) != width {
		return 0, false
	}
	n := 0
	for i := 0; i < width; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

// ListYears lists the 4-digit UTC year directories under /Internal/<session> sorted ascending.
func (c *TrimbleClient) ListYears(ctx context.Context) (years []int, scanInProg bool, err error) {
	dir, err := c.listDirectory(ctx, c.sessionPath())
	if err != nil {
		return nil, false, err
	}
	if dir.ScanInProg != 0 {
		return nil, true, nil
	}
	for _, sub := range dir.Subdirs {
		y, ok := parseFixedDigits(strings.TrimSpace(sub.Name), 4)
		if !ok || y < 2000 || y > 2100 {
			continue
		}
		years = append(years, y)
	}
	sort.Ints(years)
	return years, false, nil
}

// ListDaysFromYears walks /Internal/<session>/<YYYY>/<MM> for years >= minDay.Year()
// and returns all existing UTC day directories >= minDay sorted ascending (oldest-first).
// When minDay is zero, all existing days on the receiver are returned.
func (c *TrimbleClient) ListDaysFromYears(ctx context.Context, years []int, minDay time.Time) (days []time.Time, scanInProg bool, err error) {
	hasMin := !minDay.IsZero()
	if hasMin {
		minDay = time.Date(minDay.UTC().Year(), minDay.UTC().Month(), minDay.UTC().Day(), 0, 0, 0, 0, time.UTC)
	}

	for _, y := range years {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if hasMin && y < minDay.Year() {
			continue
		}

		yearDir, err := c.listDirectory(ctx, fmt.Sprintf("%s/%04d", c.sessionPath(), y))
		if err != nil {
			return nil, false, err
		}
		if yearDir.ScanInProg != 0 {
			return nil, true, nil
		}

		var months []int
		for _, sub := range yearDir.Subdirs {
			m, ok := parseFixedDigits(strings.TrimSpace(sub.Name), 2)
			if !ok || m < 1 || m > 12 {
				continue
			}
			if hasMin && y == minDay.Year() && time.Month(m) < minDay.Month() {
				continue
			}
			months = append(months, m)
		}
		sort.Ints(months)

		for _, m := range months {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			monthDir, err := c.listDirectory(ctx, fmt.Sprintf("%s/%04d/%02d", c.sessionPath(), y, m))
			if err != nil {
				return nil, false, err
			}
			if monthDir.ScanInProg != 0 {
				return nil, true, nil
			}

			var dayNums []int
			for _, sub := range monthDir.Subdirs {
				d, ok := parseFixedDigits(strings.TrimSpace(sub.Name), 2)
				if !ok || d < 1 || d > 31 {
					continue
				}
				dayNums = append(dayNums, d)
			}
			sort.Ints(dayNums)

			for _, d := range dayNums {
				cand := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
				if cand.Year() != y || int(cand.Month()) != m || cand.Day() != d {
					continue
				}
				if hasMin && cand.Before(minDay) {
					continue
				}
				days = append(days, cand)
			}
		}
	}
	return days, false, nil
}

// ListDay queries Trimble's fileManager.xml for all completed .T04 files on a UTC day,
// returning them sorted oldest-first. When scanInProg is true, the receiver is scanning
// internal storage after reboot and the caller should retry later.
func (c *TrimbleClient) ListDay(ctx context.Context, day time.Time) (files []FileEntry, scanInProg bool, err error) {
	dir, err := c.listDirectory(ctx, c.dayPath(day))
	if err != nil {
		return nil, false, err
	}
	if dir.ScanInProg != 0 {
		return nil, true, nil
	}

	for _, f := range dir.Files {
		name := strings.TrimSpace(f.Name)
		// Strictly accept only finalized .T04 files (reject active .T0C/.T0B/.T0A and zero-byte entries).
		if !strings.HasSuffix(name, ".T04") || f.Size <= 0 {
			continue
		}
		if gnsssync.ValidateFilename(name) != nil {
			continue
		}
		files = append(files, FileEntry{
			Name:    name,
			Size:    f.Size,
			Created: f.Created,
		})
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].Name < files[j].Name
	})
	return files, false, nil
}

// DownloadT04 downloads a finalized .T04 file into memory and verifies that its exact
// byte count matches entry.Size (required because older TRMB/1.2 firmware omits Content-Length).
func (c *TrimbleClient) DownloadT04(ctx context.Context, day time.Time, entry FileEntry) ([]byte, error) {
	if entry.Size <= 0 {
		return nil, fmt.Errorf("invalid expected size %d for %s", entry.Size, entry.Name)
	}
	maxBytes := c.maxBytes()
	if entry.Size > maxBytes {
		return nil, fmt.Errorf("%s size %d exceeds limit %d", entry.Name, entry.Size, maxBytes)
	}

	reqCtx, cancel := context.WithTimeout(ctx, defaultDownloadTimeout)
	defer cancel()

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/download" + c.dayPath(day) + "/" + url.PathEscape(entry.Name)
	req, err := c.newRequest(reqCtx, endpoint)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: unexpected status %d", entry.Name, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", entry.Name, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeded max download size %d", entry.Name, maxBytes)
	}
	if int64(len(data)) != entry.Size {
		return nil, fmt.Errorf("download %s size mismatch: got %d, want %d", entry.Name, len(data), entry.Size)
	}
	return data, nil
}

// DownloadRinexZip requests on-the-fly RINEX conversion (?format=Zipped-RNX-MIX&Ver=...)
// and validates ZIP structure and entry CRC32s in memory.
func (c *TrimbleClient) DownloadRinexZip(ctx context.Context, day time.Time, t04Name, rinexVersion string) ([]byte, error) {
	if rinexVersion == "" {
		rinexVersion = "3.04"
	}
	maxBytes := c.maxBytes()

	reqCtx, cancel := context.WithTimeout(ctx, defaultRinexTimeout)
	defer cancel()

	q := url.Values{}
	q.Set("format", "Zipped-RNX-MIX")
	q.Set("Ver", rinexVersion)
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/download" + c.dayPath(day) + "/" + url.PathEscape(t04Name) + "?" + q.Encode()

	req, err := c.newRequest(reqCtx, endpoint)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download rinex for %s: unexpected status %d", t04Name, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read rinex for %s: %w", t04Name, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("rinex for %s exceeded max download size %d", t04Name, maxBytes)
	}
	if err := gnsssync.ValidateZipReader(bytes.NewReader(data), int64(len(data))); err != nil {
		return nil, fmt.Errorf("invalid rinex zip for %s: %w", t04Name, err)
	}
	return data, nil
}

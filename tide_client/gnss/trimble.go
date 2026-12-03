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
	Path       string    `xml:"path"`
	ScanInProg int       `xml:"fScanInProg"`
	Files      []xmlFile `xml:"file"`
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

// ListDay queries Trimble's fileManager.xml for all completed .T04 files on a UTC day,
// returning them sorted newest-first. When scanInProg is true, the receiver is scanning
// internal storage after reboot and the caller should retry later.
func (c *TrimbleClient) ListDay(ctx context.Context, day time.Time) (files []FileEntry, scanInProg bool, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultListTimeout)
	defer cancel()

	dirPath := c.dayPath(day)
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/xml/dynamic/fileManager.xml?listDirectory=" + url.QueryEscape(dirPath)
	req, err := c.newRequest(reqCtx, endpoint)
	if err != nil {
		return nil, false, err
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("trimble list %s: unexpected status %d", dirPath, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, false, fmt.Errorf("read trimble list %s: %w", dirPath, err)
	}

	var dir xmlDirectory
	if err := xml.Unmarshal(body, &dir); err != nil {
		return nil, false, fmt.Errorf("parse trimble list %s: %w", dirPath, err)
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
		return files[i].Name > files[j].Name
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

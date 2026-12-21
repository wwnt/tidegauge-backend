package syncwire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

const (
	StationPath       = "/sync/station"
	RelayConfigPath   = "/relay/config"
	RelayFeedPath     = "/relay/feed"
	RelayBackfillPath = "/relay/backfill"

	DefaultMaxFrameBytes int64 = 32 << 20 // 32 MiB
)

func joinBaseURL(raw, path string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return "", errors.New("empty url")
	}
	if !strings.Contains(addr, "://") {
		return "", errors.New("base url must include scheme (e.g. http://server:7100)")
	}
	return strings.TrimRight(addr, "/") + path, nil
}

// StationURL builds the station sync HTTP upgrade endpoint URL from a server base URL.
func StationURL(raw string) (string, error) {
	return joinBaseURL(raw, StationPath)
}

// RelayConfigURL builds the relay configuration snapshot URL from an upstream base URL.
func RelayConfigURL(raw string) (string, error) {
	return joinBaseURL(raw, RelayConfigPath)
}

// RelayFeedURL builds the relay feed long-poll URL from an upstream base URL.
func RelayFeedURL(raw string) (string, error) {
	return joinBaseURL(raw, RelayFeedPath)
}

// RelayBackfillURL builds the scoped relay backfill URL from an upstream base URL.
func RelayBackfillURL(raw string) (string, error) {
	return joinBaseURL(raw, RelayBackfillPath)
}

// DoUpgrade initiates an HTTP protocol upgrade (compatible with Go net/http and nginx)
// and returns the raw bidirectional connection together with the HTTP response.
func DoUpgrade(ctx context.Context, c *http.Client, url string, h http.Header) (io.ReadWriteCloser, *http.Response, error) {
	if c == nil {
		c = &http.Client{}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil, nil, err
	}

	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}

	// net/http/response.go: isProtocolSwitchResponse() expects Upgrade: websocket.
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")

	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, err
	}

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, resp, fmt.Errorf("unexpected upgrade status: %d", resp.StatusCode)
	}

	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		_ = resp.Body.Close()
		return nil, resp, errors.New("response body does not implement io.ReadWriteCloser")
	}

	return conn, resp, nil
}

// HijackUpgrade responds with 101 Switching Protocols and hijacks the underlying TCP conn.
func HijackUpgrade(w http.ResponseWriter) (net.Conn, error) {
	w.Header().Set("Upgrade", "websocket")
	w.Header().Set("Connection", "Upgrade")
	w.WriteHeader(http.StatusSwitchingProtocols)

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	return conn, nil
}

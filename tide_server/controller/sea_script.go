package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"tide/internal/lifecycle"
	"tide/tide_server/db"
	"tide/tide_server/global"

	"github.com/PuerkitoBio/goquery"
)

//go:embed sea_stations_pos.json
var stationsPosJson []byte

var stationsPos map[string]struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

func init() {
	if err := json.Unmarshal(stationsPosJson, &stationsPos); err != nil {
		slog.Error("Failed to unmarshal sea stations's position json", "error", err)
		os.Exit(1)
	}
}

const (
	defaultIOCURL              = "https://www.ioc-sealevelmonitoring.org/list.php?operator=&showall=all&output=general"
	defaultGlossURL            = "https://www.psmsl.org/products/gloss/data/glossCoreNetwork.xml"
	defaultExternalHTTPTimeout = 90 * time.Second
	defaultIOCInterval         = 10 * time.Minute
	defaultGlossInterval       = 12 * time.Hour
	defaultIOCRetryBase        = 2 * time.Minute
	defaultIOCRetryMax         = 30 * time.Minute
	defaultGlossRetryBase      = 5 * time.Minute
	maxExternalResponseBytes   = 32 << 20
)

var (
	externalHTTPClientMu sync.RWMutex
	// externalHTTPClient 用于抓取第三方站点（IOC、PSMSL）以及 /IOCHistory 代理。
	// 必须带超时：http.Get 用的 DefaultClient 没有超时，对端挂起时调用方会永久阻塞。
	externalHTTPClient = newExternalHTTPClient("")

	// disableExternalSeaRefresh 仅供集成测试关闭后台外网抓取，避免测试向外网发请求。
	disableExternalSeaRefresh bool
)

func getExternalHTTPClient() *http.Client {
	externalHTTPClientMu.RLock()
	c := externalHTTPClient
	externalHTTPClientMu.RUnlock()
	return c
}

func configureExternalHTTPClient(proxyRaw string) {
	c := newExternalHTTPClient(proxyRaw)
	externalHTTPClientMu.Lock()
	externalHTTPClient = c
	externalHTTPClientMu.Unlock()
}

func newExternalHTTPClient(proxyRaw string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	trimmed := strings.TrimSpace(proxyRaw)
	if trimmed != "" {
		u, err := parseExternalProxyURL(trimmed)
		if err != nil {
			slog.Error("Invalid external_sea.proxy; falling back to environment/direct", "proxy", trimmed, "error", err)
		} else {
			tr.Proxy = http.ProxyURL(u)
			slog.Info("External sea data HTTP proxy enabled", "proxy", u.Redacted())
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   defaultExternalHTTPTimeout,
	}
}

func parseExternalProxyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("proxy URL missing host")
	}
	return u, nil
}

type externalSeaSyncer struct {
	client         *http.Client
	iocURL         string
	glossURL       string
	iocInterval    time.Duration
	glossInterval  time.Duration
	iocRetryBase   time.Duration
	iocRetryMax    time.Duration
	glossRetryBase time.Duration
	saveIOC        func([]db.StationSeaLevel) error
	saveGloss      func([]db.GlossStation) error
	sleepFn        func(context.Context, time.Duration) bool

	lastIOCHash   [32]byte
	hasIOCHash    bool
	lastGlossHash [32]byte
	hasGlossHash  bool
}

func newExternalSeaSyncer(client *http.Client, iocInterval, glossInterval time.Duration) *externalSeaSyncer {
	if client == nil {
		client = getExternalHTTPClient()
	}
	if iocInterval <= 0 {
		iocInterval = defaultIOCInterval
	}
	if glossInterval <= 0 {
		glossInterval = defaultGlossInterval
	}
	iocRetryMax := maxDuration(3*iocInterval, defaultIOCRetryMax)
	return &externalSeaSyncer{
		client:         client,
		iocURL:         defaultIOCURL,
		glossURL:       defaultGlossURL,
		iocInterval:    iocInterval,
		glossInterval:  glossInterval,
		iocRetryBase:   defaultIOCRetryBase,
		iocRetryMax:    iocRetryMax,
		glossRetryBase: defaultGlossRetryBase,
		saveIOC:        db.UpdateSeaLevel,
		saveGloss:      db.UpdateStationInfoGlossAll,
	}
}

// startExternalSeaRefresh 按各自独立的周期启动 IOC 与 GLOSS 后台刷新协程。
// 两个抓取函数解析的是第三方网页/XML，格式随时可能变；任何一次 panic 都只应让这一轮失败，
// 不能让整个服务进程退出。
func startExternalSeaRefresh(lc *lifecycle.Lifecycle) {
	iocInterval := time.Duration(global.Config.ExternalSea.IOCIntervalMin) * time.Minute
	glossInterval := time.Duration(global.Config.ExternalSea.GlossIntervalHours) * time.Hour
	syncer := newExternalSeaSyncer(getExternalHTTPClient(), iocInterval, glossInterval)
	slog.Info("Starting external sea data refresh loops",
		"ioc_interval", syncer.iocInterval,
		"gloss_interval", syncer.glossInterval,
	)
	lc.Go("external-sea-ioc", func(ctx context.Context) {
		syncer.runLoop(ctx, "ioc", syncer.iocInterval, syncer.iocRetryBase, syncer.iocRetryMax, syncer.refreshIOC)
	})
	lc.Go("external-sea-gloss", func(ctx context.Context) {
		syncer.runLoop(ctx, "gloss", syncer.glossInterval, syncer.glossRetryBase, syncer.glossInterval, syncer.refreshGloss)
	})
}

func (s *externalSeaSyncer) sleep(ctx context.Context, d time.Duration) bool {
	if s.sleepFn != nil {
		return s.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *externalSeaSyncer) runLoop(
	ctx context.Context,
	name string,
	interval time.Duration,
	retryBase time.Duration,
	retryMax time.Duration,
	fn func(context.Context) error,
) {
	if retryBase <= 0 || retryBase > interval {
		retryBase = interval
	}
	if retryMax < retryBase {
		retryMax = retryBase
	}
	failures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		err := runSafe(name, func() error { return fn(ctx) })
		var wait time.Duration
		if err == nil {
			if failures > 0 {
				slog.Info("External sea data refresh recovered", "task", name, "after_failures", failures)
			}
			failures = 0
			wait = interval
		} else {
			if ctx.Err() != nil {
				return
			}
			failures++
			wait = backoffDuration(retryBase, retryMax, failures)
			slog.Warn("External sea data refresh failed, will retry",
				"task", name,
				"consecutive_failures", failures,
				"next_retry", wait,
				"error", err,
			)
		}
		if !s.sleep(ctx, wait) {
			return
		}
	}
}

func runSafe(name string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("External sea data refresh panicked", "task", name, "panic", r)
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn()
}

func backoffDuration(base, maxD time.Duration, failures int) time.Duration {
	if failures <= 1 || base >= maxD {
		return minDuration(base, maxD)
	}
	d := base
	for i := 1; i < failures; i++ {
		if d >= maxD/2 {
			return maxD
		}
		d *= 2
	}
	return d
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

func (s *externalSeaSyncer) fetchBody(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	limited := io.LimitReader(resp.Body, maxExternalResponseBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(body) > maxExternalResponseBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxExternalResponseBytes)
	}
	return body, nil
}

func (s *externalSeaSyncer) refreshIOC(ctx context.Context) error {
	body, err := s.fetchBody(ctx, s.iocURL)
	if err != nil {
		return fmt.Errorf("fetch IOC sea level data: %w", err)
	}
	data, err := parseIOCSeaLevels(bytes.NewReader(body))
	if err != nil {
		return err
	}
	hash := hashSeaLevels(data)
	if s.hasIOCHash && hash == s.lastIOCHash {
		slog.Debug("IOC sea level data unchanged, skipping DB write", "rows", len(data))
		return nil
	}
	if err := s.saveIOC(data); err != nil {
		return fmt.Errorf("update IOC sea level data: %w", err)
	}
	s.lastIOCHash = hash
	s.hasIOCHash = true
	slog.Info("Updated IOC sea level data", "rows", len(data))
	return nil
}

func parseIOCSeaLevels(r io.Reader) ([]db.StationSeaLevel, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return nil, fmt.Errorf("parse IOC HTML: %w", err)
	}

	const headerRows = 3
	tr := doc.Find("div.maincontent > table > tbody > tr > td > form > table > tbody > tr")
	// goquery 的 Slice 不做越界检查：页面不是预期的表格（维护页、改版）时直接切片会 panic。
	if tr.Length() <= headerRows {
		return nil, fmt.Errorf("unexpected IOC page layout (rows=%d), keeping previous data", tr.Length())
	}
	tr = tr.Slice(headerRows, goquery.ToEnd)
	var data []db.StationSeaLevel
	tr.Each(func(_ int, selection *goquery.Selection) {
		td := selection.Children()
		levelStr := strings.TrimSpace(td.Eq(6).Text())
		if levelStr == "" || levelStr == "-999" {
			return
		}
		level, err := strconv.ParseFloat(levelStr, 64)
		if err != nil {
			return
		}

		code := strings.TrimSpace(td.Eq(0).Text())
		pos, ok := stationsPos[code]
		if !ok {
			return
		}
		data = append(data, db.StationSeaLevel{Code: code, Lat: pos.Lat, Lon: pos.Lon, Level: level})
	})
	// UpdateSeaLevel 先清空再写入；一行有效数据都没解析出来时不要用空结果覆盖上一轮的数据。
	if len(data) == 0 {
		return nil, errors.New("no sea level rows parsed from IOC page, keeping previous data")
	}
	return data, nil
}

func hashSeaLevels(data []db.StationSeaLevel) [32]byte {
	h := sha256.New()
	for _, row := range data {
		_, _ = io.WriteString(h, row.Code)
		_, _ = h.Write([]byte{'\t'})
		_, _ = io.WriteString(h, strconv.FormatFloat(row.Lat, 'g', -1, 64))
		_, _ = h.Write([]byte{'\t'})
		_, _ = io.WriteString(h, strconv.FormatFloat(row.Lon, 'g', -1, 64))
		_, _ = h.Write([]byte{'\t'})
		_, _ = io.WriteString(h, strconv.FormatFloat(row.Level, 'g', -1, 64))
		_, _ = h.Write([]byte{'\n'})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

type glossCoreNetwork struct {
	XMLName          xml.Name         `xml:"glossCoreNetwork"`
	ActiveDefinition activeDefinition `xml:"activeDefinition"`
	GlossStations    glossStations    `xml:"glossStations"`
}

type activeDefinition struct {
	XMLName   xml.Name `xml:"activeDefinition"`
	Bodc      string   `xml:"bodc"`
	Psmsl     string   `xml:"psmsl"`
	PsmslRlr  string   `xml:"psmslRlr"`
	Jasl      string   `xml:"jasl"`
	Sonel     string   `xml:"sonel"`
	UhslcFast string   `xml:"uhslcFast"`
	Vliz      string   `xml:"vliz"`
}

type glossStations struct {
	XMLName  xml.Name          `xml:"glossStations"`
	Stations []db.GlossStation `xml:"station"`
}

func (s *externalSeaSyncer) refreshGloss(ctx context.Context) error {
	body, err := s.fetchBody(ctx, s.glossURL)
	if err != nil {
		return fmt.Errorf("fetch GLOSS core network data: %w", err)
	}
	rawHash := sha256.Sum256(body)
	if s.hasGlossHash && rawHash == s.lastGlossHash {
		slog.Debug("GLOSS core network XML unchanged, skipping DB write")
		return nil
	}
	stations, err := parseGlossCoreNetwork(body)
	if err != nil {
		return err
	}
	if err := s.saveGloss(stations); err != nil {
		return fmt.Errorf("update GLOSS station data: %w", err)
	}
	s.lastGlossHash = rawHash
	s.hasGlossHash = true
	slog.Info("Updated GLOSS core network data", "rows", len(stations))
	return nil
}

func parseGlossCoreNetwork(body []byte) ([]db.GlossStation, error) {
	var tmp glossCoreNetwork
	if err := xml.Unmarshal(body, &tmp); err != nil {
		return nil, fmt.Errorf("decode GLOSS XML data: %w", err)
	}
	if len(tmp.GlossStations.Stations) == 0 {
		return nil, errors.New("no GLOSS stations parsed from XML, keeping previous data")
	}
	tmp.GlossStations.Stations = append(tmp.GlossStations.Stations, db.GlossStation{
		Id:              0,
		Name:            "LastestDate",
		Country:         "-",
		Latitude:        0,
		Longitude:       0,
		LatestPsmsl:     tmp.ActiveDefinition.Psmsl,
		LatestPsmslRlr:  tmp.ActiveDefinition.PsmslRlr,
		LatestBodc:      tmp.ActiveDefinition.Bodc,
		LatestSonel:     tmp.ActiveDefinition.Sonel,
		LatestJasl:      tmp.ActiveDefinition.Jasl,
		LatestUhslcFast: tmp.ActiveDefinition.UhslcFast,
		LatestVliz:      tmp.ActiveDefinition.Vliz,
	})
	return tmp.GlossStations.Stations, nil
}

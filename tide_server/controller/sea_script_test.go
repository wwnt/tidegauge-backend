package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"tide/tide_server/db"

	"github.com/stretchr/testify/require"
)

func TestNewExternalHTTPClientProxy(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://www.ioc-sealevelmonitoring.org/list.php", nil)
	require.NoError(t, err)

	client := newExternalHTTPClient("http://proxy.navi-tech.net:808")
	tr, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	gotProxy, err := tr.Proxy(req)
	require.NoError(t, err)
	require.NotNil(t, gotProxy)
	require.Equal(t, "http://proxy.navi-tech.net:808", gotProxy.String())

	// Invalid proxy URL should safely fall back without panicking.
	fallbackClient := newExternalHTTPClient("ftp://invalid-scheme.example:21")
	fallbackTr, ok := fallbackClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, fallbackTr.Proxy)

	emptyClient := newExternalHTTPClient("")
	emptyTr, ok := emptyClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, emptyTr.Proxy)
}

func TestExternalSeaSyncerIOCDedupeAndEmptyGuard(t *testing.T) {
	const pageV1 = `<html><body><div class="maincontent"><table><tbody><tr><td><form><table><tbody>
<tr><td>h1</td></tr><tr><td>h2</td></tr><tr><td>h3</td></tr>
<tr><td>AN15</td><td>a</td><td>b</td><td>c</td><td>d</td><td>e</td><td>1.23</td></tr>
<tr><td>AZ42</td><td>a</td><td>b</td><td>c</td><td>d</td><td>e</td><td>-999</td></tr>
<tr><td>UNKNOWN</td><td>a</td><td>b</td><td>c</td><td>d</td><td>e</td><td>2.34</td></tr>
</tbody></table></form></td></tr></tbody></table></div></body></html>`
	const pageV2 = `<html><body><div class="maincontent"><table><tbody><tr><td><form><table><tbody>
<tr><td>h1</td></tr><tr><td>h2</td></tr><tr><td>h3</td></tr>
<tr><td>AN15</td><td>a</td><td>b</td><td>c</td><td>d</td><td>e</td><td>1.56</td></tr>
</tbody></table></form></td></tr></tbody></table></div></body></html>`
	const pageEmpty = `<html><body><div>maintenance</div></body></html>`

	var body atomic.Value
	body.Store(pageV1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	var writes [][]db.StationSeaLevel
	syncer := newExternalSeaSyncer(srv.Client(), 10*time.Minute, 12*time.Hour)
	syncer.iocURL = srv.URL
	syncer.saveIOC = func(rows []db.StationSeaLevel) error {
		writes = append(writes, rows)
		return nil
	}

	ctx := context.Background()
	require.NoError(t, syncer.refreshIOC(ctx))
	require.Len(t, writes, 1)
	require.Equal(t, []db.StationSeaLevel{{Code: "AN15", Lat: 43.625, Lon: 13.507, Level: 1.23}}, writes[0])

	// Same payload: should skip DB write.
	require.NoError(t, syncer.refreshIOC(ctx))
	require.Len(t, writes, 1)

	// Updated value: should write again.
	body.Store(pageV2)
	require.NoError(t, syncer.refreshIOC(ctx))
	require.Len(t, writes, 2)
	require.Equal(t, 1.56, writes[1][0].Level)

	// Broken/maintenance page: should return error and NOT overwrite DB.
	body.Store(pageEmpty)
	require.Error(t, syncer.refreshIOC(ctx))
	require.Len(t, writes, 2)
}

func TestExternalSeaSyncerGlossDedupeAndEmptyGuard(t *testing.T) {
	const xmlV1 = `<?xml version="1.0" encoding="UTF-8"?>
<glossCoreNetwork>
  <activeDefinition>
    <bodc>2021</bodc><psmsl>2021-11</psmsl><psmslRlr>2021-11</psmslRlr>
    <jasl>2023-11-23</jasl><sonel>2026-05-24</sonel><uhslcFast>2026-05-24</uhslcFast><vliz>2026-10-23</vliz>
  </activeDefinition>
  <glossStations>
    <station id="1"><name>StationA</name><country>FR</country><latitude>10.5</latitude><longitude>-20.25</longitude><latestVliz>2026-10-23</latestVliz></station>
  </glossStations>
</glossCoreNetwork>`
	const xmlEmpty = `<?xml version="1.0" encoding="UTF-8"?><glossCoreNetwork><glossStations></glossStations></glossCoreNetwork>`

	var body atomic.Value
	body.Store(xmlV1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	var writes [][]db.GlossStation
	syncer := newExternalSeaSyncer(srv.Client(), 10*time.Minute, 12*time.Hour)
	syncer.glossURL = srv.URL
	syncer.saveGloss = func(rows []db.GlossStation) error {
		writes = append(writes, rows)
		return nil
	}

	ctx := context.Background()
	require.NoError(t, syncer.refreshGloss(ctx))
	require.Len(t, writes, 1)
	require.Len(t, writes[0], 2)
	require.Equal(t, "StationA", writes[0][0].Name)
	require.Equal(t, "LastestDate", writes[0][1].Name)
	require.Equal(t, "2026-10-23", writes[0][1].LatestVliz)

	// Identical XML: must skip DB write.
	require.NoError(t, syncer.refreshGloss(ctx))
	require.Len(t, writes, 1)

	// Empty station list: must fail without overwriting DB.
	body.Store(xmlEmpty)
	require.Error(t, syncer.refreshGloss(ctx))
	require.Len(t, writes, 1)
}

func TestExternalSeaSyncerBackoffAndRecovery(t *testing.T) {
	syncer := newExternalSeaSyncer(&http.Client{}, 10*time.Minute, 12*time.Hour)
	var sleeps []time.Duration
	syncer.sleepFn = func(_ context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		return len(sleeps) < 5
	}

	attempt := 0
	syncer.runLoop(context.Background(), "test-ioc", 10*time.Minute, 2*time.Minute, 10*time.Minute, func(context.Context) error {
		attempt++
		switch attempt {
		case 1, 2, 3, 4:
			return errors.New("boom")
		default:
			return nil
		}
	})

	require.Equal(t, []time.Duration{
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		10 * time.Minute, // capped at retryMax
		10 * time.Minute, // recovered to normal interval
	}, sleeps)
}

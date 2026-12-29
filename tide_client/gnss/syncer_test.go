package gnss

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	shared "tide/internal/gnsssync"
	servergnss "tide/tide_server/gnsssync"
)

func makeTestZip(t *testing.T, stem string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, suffix := range []string{"_MO.rnx", "_MN.rnx"} {
		w, err := zw.Create(stem + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("RINEX 3.04 " + stem + suffix)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type mockTrimble struct {
	mu           sync.Mutex
	user, pass   string
	session      string
	scanInProg   bool
	truncateName string // simulate TRMB/1.2 EOF truncation (no Content-Length)
	corruptZip   string
	files        map[string]map[string][]byte // date -> filename -> raw bytes
	zips         map[string]map[string][]byte // date -> t04 filename -> zip bytes
	listHits     map[string]int
	dlHits       []string
}

func (m *mockTrimble) handler(w http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok || u != m.user || p != m.pass {
		w.Header().Set("WWW-Authenticate", `Basic realm="Trimble"`)
		http.Error(w, "<html><h1>Need authorization</h1></html>", http.StatusUnauthorized)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if r.URL.Path == "/xml/dynamic/fileManager.xml" {
		dir := strings.TrimRight(r.URL.Query().Get("listDirectory"), "/")
		m.listHits[dir]++
		if m.scanInProg {
			_, _ = fmt.Fprintf(w, `<directory><path>%s</path><fScanInProg>1</fScanInProg><regfiles>0</regfiles></directory>`, dir)
			return
		}

		sessionRoot := "/Internal/" + m.session
		w.Header().Set("Content-Type", "application/xml")

		// Session / Year / Month directory listings returning <subdir><name>...</name></subdir>.
		if dir == sessionRoot {
			years := make(map[string]bool)
			for dateStr := range m.files {
				if parts := strings.Split(dateStr, "-"); len(parts) == 3 {
					years[parts[0]] = true
				}
			}
			writeSubdirXML(w, dir, years)
			return
		}
		if rest, ok := strings.CutPrefix(dir, sessionRoot+"/"); ok {
			parts := strings.Split(rest, "/")
			switch len(parts) {
			case 1: // YYYY -> months
				months := make(map[string]bool)
				for dateStr := range m.files {
					if dp := strings.Split(dateStr, "-"); len(dp) == 3 && dp[0] == parts[0] {
						months[dp[1]] = true
					}
				}
				writeSubdirXML(w, dir, months)
				return
			case 2: // YYYY/MM -> days
				days := make(map[string]bool)
				for dateStr := range m.files {
					if dp := strings.Split(dateStr, "-"); len(dp) == 3 && dp[0] == parts[0] && dp[1] == parts[1] {
						days[dp[2]] = true
					}
				}
				writeSubdirXML(w, dir, days)
				return
			case 3: // YYYY/MM/DD -> files
				dateStr := parts[0] + "-" + parts[1] + "-" + parts[2]
				var b strings.Builder
				fmt.Fprintf(&b, `<directory><path>%s</path>`, dir)
				for name, data := range m.files[dateStr] {
					fmt.Fprintf(&b, `<file><name>%s</name><created>1480255200</created><size>%d</size><attr>0</attr></file>`, name, len(data))
				}
				// Include an active .T0C to ensure TrimbleClient ignores it even if ever returned.
				if len(m.files[dateStr]) > 0 {
					b.WriteString(`<file><name>NG01202612031500A.T0C</name><created>1480258800</created><size>524288</size><attr>0</attr></file>`)
				}
				fmt.Fprintf(&b, `<regfiles>%d</regfiles></directory>`, len(m.files[dateStr]))
				_, _ = w.Write([]byte(b.String()))
				return
			}
		}
		fmt.Fprintf(w, `<directory><path>%s</path><regfiles>0</regfiles><subdircount>0</subdircount></directory>`, dir)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/download/Internal/"+m.session+"/") {
		rest := strings.TrimPrefix(r.URL.Path, "/download/Internal/"+m.session+"/")
		parts := strings.Split(rest, "/")
		if len(parts) != 4 {
			http.NotFound(w, r)
			return
		}
		dateStr := parts[0] + "-" + parts[1] + "-" + parts[2]
		name := parts[3]

		if r.URL.Query().Get("format") == "Zipped-RNX-MIX" {
			m.dlHits = append(m.dlHits, dateStr+"/"+name+"?rinex="+r.URL.Query().Get("Ver"))
			if m.corruptZip == name {
				w.Header().Set("Content-Type", "application/zip")
				_, _ = w.Write([]byte("truncated-zip"))
				return
			}
			zdata, exists := m.zips[dateStr][name]
			if !exists {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zdata)
			return
		}

		data, exists := m.files[dateStr][name]
		if !exists {
			http.NotFound(w, r)
			return
		}
		m.dlHits = append(m.dlHits, dateStr+"/"+name)
		// Simulate TRMB/1.2 omitting Content-Length (flushed chunked/EOF) and truncating on demand.
		if m.truncateName == name {
			data = data[:len(data)/2]
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
		return
	}

	http.NotFound(w, r)
}

func writeSubdirXML(w http.ResponseWriter, dir string, set map[string]bool) {
	names := make([]string, 0, len(set))
	for k := range set {
		names = append(names, k)
	}
	// Trimble returns subdirs newest-first on real hardware; keep descending order to test client sorting.
	sort.Slice(names, func(i, j int) bool { return names[i] > names[j] })
	var b strings.Builder
	fmt.Fprintf(&b, `<directory><path>%s</path><regfiles>0</regfiles>`, dir)
	for _, n := range names {
		fmt.Fprintf(&b, `<subdir><name>%s</name></subdir>`, n)
	}
	fmt.Fprintf(&b, `<subdircount>%d</subdircount></directory>`, len(names))
	_, _ = w.Write([]byte(b.String()))
}

func TestSyncer_ReconcileOldestFirstAutoHealAndPendingRetry(t *testing.T) {
	storageRoot := t.TempDir()
	now := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)

	t04Day1H1 := bytes.Repeat([]byte("D1H1"), 300)
	t04Day2H1 := bytes.Repeat([]byte("D2H1"), 400)
	t04Day3H1 := bytes.Repeat([]byte("D3H1"), 500)
	t04Day3H2 := bytes.Repeat([]byte("D3H2"), 600)

	mock := &mockTrimble{
		user:     "admin",
		pass:     "wwnt$admin",
		session:  "t04",
		listHits: make(map[string]int),
		files: map[string]map[string][]byte{
			"2026-12-01": {"NG01202612010800A.T04": t04Day1H1},
			"2026-12-02": {"NG01202612021400A.T04": t04Day2H1},
			"2026-12-03": {
				"NG01202612030700A.T04": t04Day3H1,
				"NG01202612030800A.T04": t04Day3H2,
			},
		},
		zips: map[string]map[string][]byte{
			"2026-12-01": {"NG01202612010800A.T04": makeTestZip(t, "NG01202612010800A")},
			"2026-12-02": {"NG01202612021400A.T04": makeTestZip(t, "NG01202612021400A")},
			"2026-12-03": {
				"NG01202612030700A.T04": makeTestZip(t, "NG01202612030700A"),
				"NG01202612030800A.T04": makeTestZip(t, "NG01202612030800A"),
			},
		},
	}
	trimbleSrv := httptest.NewServer(http.HandlerFunc(mock.handler))
	defer trimbleSrv.Close()

	gnssSrv := &servergnss.Server{
		StorageRoot: storageRoot,
		Stations: map[string]servergnss.StationPolicy{
			"lagos1": {Dir: "Lagos", Token: "secret-tok"},
		},
	}

	var failOnce atomic.Bool
	uploadMux := http.NewServeMux()
	uploadMux.HandleFunc("GET "+shared.ManifestPath, gnssSrv.ManifestHandler)
	uploadMux.HandleFunc("PUT "+shared.UploadPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") == "NG01202612010800A.zip" && failOnce.CompareAndSwap(true, false) {
			http.Error(w, "simulated transient error", http.StatusInternalServerError)
			return
		}
		gnssSrv.UploadHandler(w, r)
	})
	server := httptest.NewServer(uploadMux)
	defer server.Close()

	// Pre-seed a truncated 10-byte file on 2026-12-02 (server latest_date = 2026-12-02,
	// so tail manifest covers 2026-12-01..2026-12-02).
	legacyDir := filepath.Join(storageRoot, "Lagos", "RefData.26", "Month.Dec", "Day.02")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "NG01202612021400A.T04"), []byte("half-sftp!"), 0644); err != nil {
		t.Fatal(err)
	}

	s, err := NewSyncer(Config{
		ReceiverURL:       trimbleSrv.URL,
		Username:          "admin",
		Password:          "wwnt$admin",
		Session:           "t04",
		RinexVersion:      "3.04",
		UploadRinex:       true,
		UploadBaseURL:     server.URL,
		StationIdentifier: "lagos1",
		UploadToken:       "secret-tok",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	// 1. First reconcile fails on 2026-12-01 zip, heals 2026-12-02, and uploads 2026-12-03 oldest-first.
	failOnce.Store(true)
	if err := s.SyncOnce(context.Background(), true); err == nil {
		t.Fatal("expected error from simulated server failure on 2026-12-01 zip")
	}

	wantOrder := []string{
		"2026-12-01/NG01202612010800A.T04",
		"2026-12-01/NG01202612010800A.T04?rinex=3.04",
		"2026-12-02/NG01202612021400A.T04",
		"2026-12-02/NG01202612021400A.T04?rinex=3.04",
		"2026-12-03/NG01202612030700A.T04",
		"2026-12-03/NG01202612030700A.T04?rinex=3.04",
		"2026-12-03/NG01202612030800A.T04",
		"2026-12-03/NG01202612030800A.T04?rinex=3.04",
	}
	mock.mu.Lock()
	if len(mock.dlHits) != len(wantOrder) {
		t.Fatalf("unexpected dlHits count: got %v, want %v", mock.dlHits, wantOrder)
	}
	for i, want := range wantOrder {
		if mock.dlHits[i] != want {
			t.Fatalf("dlHits[%d] = %q, want %q (full=%v)", i, mock.dlHits[i], want, mock.dlHits)
		}
	}
	mock.dlHits = nil
	mock.mu.Unlock()

	// Verify legacy truncated file on 2026-12-02 was auto-healed to full size.
	healed, err := os.ReadFile(filepath.Join(legacyDir, "NG01202612021400A.T04"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(healed, t04Day2H1) {
		t.Fatalf("legacy truncated file was not auto-healed: got %d bytes, want %d", len(healed), len(t04Day2H1))
	}

	// 2. Next reconcile on the running syncer retries ONLY the failed 2026-12-01 zip
	// even though server latest_date has already moved forward to 2026-12-03!
	if err := s.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("retry reconcile failed: %v", err)
	}
	mock.mu.Lock()
	gotRetry := append([]string(nil), mock.dlHits...)
	mock.dlHits = nil
	mock.mu.Unlock()
	if len(gotRetry) != 1 || gotRetry[0] != "2026-12-01/NG01202612010800A.T04?rinex=3.04" {
		t.Fatalf("expected only missing 12-01 zip on retry, got %v", gotRetry)
	}

	// 3. Steady-state routine sync does zero downloads and zero server calls.
	if err := s.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("steady-state SyncOnce failed: %v", err)
	}
	mock.mu.Lock()
	steadyDls := append([]string(nil), mock.dlHits...)
	mock.mu.Unlock()
	if len(steadyDls) != 0 {
		t.Fatalf("expected zero downloads in steady state, got %v", steadyDls)
	}
}

func TestSyncer_RejectsTruncatedT04AndScanInProgress(t *testing.T) {
	storageRoot := t.TempDir()
	now := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)

	mock := &mockTrimble{
		user:         "admin",
		pass:         "pw",
		session:      "wwnt",
		truncateName: "PT03202612030800A.T04",
		listHits:     make(map[string]int),
		files: map[string]map[string][]byte{
			"2026-12-03": {"PT03202612030800A.T04": bytes.Repeat([]byte("PT"), 500)},
		},
		zips: map[string]map[string][]byte{
			"2026-12-03": {"PT03202612030800A.T04": makeTestZip(t, "PT03202612030800A")},
		},
	}
	trimbleSrv := httptest.NewServer(http.HandlerFunc(mock.handler))
	defer trimbleSrv.Close()

	gnssSrv := &servergnss.Server{
		StorageRoot: storageRoot,
		Stations:    map[string]servergnss.StationPolicy{"santamaria": {Dir: "SantaMaria", Token: "tok"}},
	}
	var manifestHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+shared.ManifestPath, func(w http.ResponseWriter, r *http.Request) {
		manifestHits.Add(1)
		gnssSrv.ManifestHandler(w, r)
	})
	mux.HandleFunc("PUT "+shared.UploadPath, gnssSrv.UploadHandler)
	server := httptest.NewServer(mux)
	defer server.Close()

	s, err := NewSyncer(Config{
		ReceiverURL:       trimbleSrv.URL,
		Username:          "admin",
		Password:          "pw",
		Session:           "wwnt",
		UploadRinex:       false,
		UploadBaseURL:     server.URL,
		StationIdentifier: "santamaria",
		UploadToken:       "tok",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	// Truncated TRMB/1.2 download must fail and NOT be uploaded to server.
	if err := s.SyncOnce(context.Background(), false); err == nil {
		t.Fatal("expected size mismatch error for truncated T04")
	}
	dst := filepath.Join(storageRoot, "SantaMaria", "RefData.26", "Month.Dec", "Day.03", "PT03202612030800A.T04")
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("truncated T04 must never be uploaded to server")
	}

	// Receiver reporting fScanInProg=1 must abort cleanly with 0 manifest hits on both routine and reconcile.
	mock.mu.Lock()
	mock.scanInProg = true
	mock.mu.Unlock()
	if err := s.SyncOnce(context.Background(), false); err != errReceiverScanning {
		t.Fatalf("routine scan err = %v, want errReceiverScanning", err)
	}
	if err := s.SyncOnce(context.Background(), true); err != errReceiverScanning {
		t.Fatalf("reconcile scan err = %v, want errReceiverScanning", err)
	}
	if got := manifestHits.Swap(0); got != 0 {
		t.Fatalf("scan manifestHits = %d, want 0", got)
	}
}

func TestSyncer_ZeroManifestSteadyStateAndLongOutageExceedingRetention(t *testing.T) {
	storageRoot := t.TempDir()
	now := time.Date(2026, 12, 22, 9, 30, 0, 0, time.UTC)

	// Simulate an outage of >200 days: server's latest stored file is from 2025-06-01,
	// while the receiver (8 GiB retention) has already rotated away everything before 2026-09-10
	// and currently holds days from 2026-09-10 through 2026-12-22 (sampled here across 3 months).
	oldServerDir := filepath.Join(storageRoot, "Raivavae", "RefData.25", "Month.Jun", "Day.01")
	if err := os.MkdirAll(oldServerDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldServerDir, "PF01202506010800A.T04"), []byte("old-before-outage"), 0644); err != nil {
		t.Fatal(err)
	}

	dSep := bytes.Repeat([]byte("SEP"), 100)
	dNov := bytes.Repeat([]byte("NOV"), 110)
	dDec1 := bytes.Repeat([]byte("DEC1"), 120)
	dDec2 := bytes.Repeat([]byte("DEC2"), 130)

	mock := &mockTrimble{
		user:     "admin",
		pass:     "pw",
		session:  "navitech",
		listHits: make(map[string]int),
		files: map[string]map[string][]byte{
			"2026-09-10": {"PF01202609100800A.T04": dSep},
			"2026-11-15": {"PF01202611150800A.T04": dNov},
			"2026-12-22": {"PF01202612220700A.T04": dDec1},
		},
		zips: map[string]map[string][]byte{
			"2026-09-10": {"PF01202609100800A.T04": makeTestZip(t, "PF01202609100800A")},
			"2026-11-15": {"PF01202611150800A.T04": makeTestZip(t, "PF01202611150800A")},
			"2026-12-22": {"PF01202612220700A.T04": makeTestZip(t, "PF01202612220700A")},
		},
	}
	trimbleSrv := httptest.NewServer(http.HandlerFunc(mock.handler))
	defer trimbleSrv.Close()

	gnssSrv := &servergnss.Server{
		StorageRoot: storageRoot,
		Stations:    map[string]servergnss.StationPolicy{"tahiti1": {Dir: "Raivavae", Token: "tok"}},
	}

	var manifestHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+shared.ManifestPath, func(w http.ResponseWriter, r *http.Request) {
		manifestHits.Add(1)
		gnssSrv.ManifestHandler(w, r)
	})
	mux.HandleFunc("PUT "+shared.UploadPath, gnssSrv.UploadHandler)
	server := httptest.NewServer(mux)
	defer server.Close()

	s, err := NewSyncer(Config{
		ReceiverURL:       trimbleSrv.URL,
		Username:          "admin",
		Password:          "pw",
		Session:           "navitech",
		UploadRinex:       true,
		UploadBaseURL:     server.URL,
		StationIdentifier: "tahiti1",
		UploadToken:       "tok",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	// 1. Reconcile after >1 year outage exceeding receiver retention:
	// hits tail manifest once, skips all rotated-off 2025/2026-01..08 dates without querying them,
	// and uploads every day still on the receiver (>30 days old!) in oldest-first order.
	if err := s.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("long-outage reconcile failed: %v", err)
	}
	if got := manifestHits.Swap(0); got != 1 {
		t.Fatalf("reconcile manifestHits = %d, want 1", got)
	}
	mock.mu.Lock()
	if mock.listHits["/Internal/navitech/2025"] != 0 || mock.listHits["/Internal/navitech/2026/08"] != 0 {
		t.Fatalf("must not query rotated-off receiver dates, listHits=%v", mock.listHits)
	}
	wantBackfill := []string{
		"2026-09-10/PF01202609100800A.T04",
		"2026-09-10/PF01202609100800A.T04?rinex=3.04",
		"2026-11-15/PF01202611150800A.T04",
		"2026-11-15/PF01202611150800A.T04?rinex=3.04",
		"2026-12-22/PF01202612220700A.T04",
		"2026-12-22/PF01202612220700A.T04?rinex=3.04",
	}
	if len(mock.dlHits) != len(wantBackfill) {
		t.Fatalf("backfill dlHits = %v, want %v", mock.dlHits, wantBackfill)
	}
	for i, want := range wantBackfill {
		if mock.dlHits[i] != want {
			t.Fatalf("backfill dlHits[%d] = %q, want %q", i, mock.dlHits[i], want)
		}
	}
	mock.dlHits = nil
	mock.mu.Unlock()

	// 2. Idle routine poll sends 0 manifest requests and 0 uploads.
	if err := s.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("idle routine sync failed: %v", err)
	}
	if got := manifestHits.Swap(0); got != 0 {
		t.Fatalf("idle routine manifestHits = %d, want 0", got)
	}

	// 3. New hourly file closes -> routine sync uploads directly with 0 manifest requests!
	mock.mu.Lock()
	mock.files["2026-12-22"]["PF01202612220800A.T04"] = dDec2
	mock.zips["2026-12-22"]["PF01202612220800A.T04"] = makeTestZip(t, "PF01202612220800A")
	mock.mu.Unlock()

	if err := s.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("new-hour routine sync failed: %v", err)
	}
	if got := manifestHits.Swap(0); got != 0 {
		t.Fatalf("new-hour routine manifestHits = %d, want 0", got)
	}
	uploadedDec2, err := os.ReadFile(filepath.Join(storageRoot, "Raivavae", "RefData.26", "Month.Dec", "Day.22", "PF01202612220800A.T04"))
	if err != nil || !bytes.Equal(uploadedDec2, dDec2) {
		t.Fatalf("new hourly file not stored cleanly: err=%v len=%d", err, len(uploadedDec2))
	}

	// 4. Across UTC midnight, yesterday's final 23:00 hour uploads cleanly with 0 manifest requests.
	s.now = func() time.Time { return time.Date(2026, 12, 23, 0, 5, 0, 0, time.UTC) }
	dDec23 := bytes.Repeat([]byte("H23"), 140)
	mock.mu.Lock()
	mock.files["2026-12-22"]["PF01202612222300A.T04"] = dDec23
	mock.zips["2026-12-22"]["PF01202612222300A.T04"] = makeTestZip(t, "PF01202612222300A")
	mock.dlHits = nil
	mock.mu.Unlock()

	if err := s.SyncOnce(context.Background(), false); err != nil {
		t.Fatalf("midnight rollover routine sync failed: %v", err)
	}
	if got := manifestHits.Swap(0); got != 0 {
		t.Fatalf("midnight rollover manifestHits = %d, want 0", got)
	}
	mock.mu.Lock()
	gotRollover := append([]string(nil), mock.dlHits...)
	mock.mu.Unlock()
	if len(gotRollover) != 2 || gotRollover[0] != "2026-12-22/PF01202612222300A.T04" || gotRollover[1] != "2026-12-22/PF01202612222300A.T04?rinex=3.04" {
		t.Fatalf("unexpected rollover downloads: %v", gotRollover)
	}

	// 5. Reconcile when local receiver is offline makes 0 manifest requests.
	trimbleSrv.Close()
	if err := s.SyncOnce(context.Background(), true); err == nil {
		t.Fatal("expected error during reconcile when receiver is offline")
	}
	if got := manifestHits.Swap(0); got != 0 {
		t.Fatalf("offline receiver reconcile manifestHits = %d, want 0", got)
	}
}

func TestSyncer_BrandNewServerSyncsAllReceiverDaysAndDropsRotatedPendingDay(t *testing.T) {
	storageRoot := t.TempDir()
	now := time.Date(2026, 12, 22, 9, 30, 0, 0, time.UTC)

	d1 := bytes.Repeat([]byte("D1"), 150)
	d2 := bytes.Repeat([]byte("D2"), 160)

	mock := &mockTrimble{
		user:     "admin",
		pass:     "pw",
		session:  "t04",
		listHits: make(map[string]int),
		files: map[string]map[string][]byte{
			"2026-10-01": {"Trim202610010800A.T04": d1},
			"2026-12-22": {"Trim202612220200A.T04": d2},
		},
		zips: map[string]map[string][]byte{
			"2026-10-01": {"Trim202610010800A.T04": makeTestZip(t, "Trim202610010800A")},
			"2026-12-22": {"Trim202612220200A.T04": makeTestZip(t, "Trim202612220200A")},
		},
	}
	trimbleSrv := httptest.NewServer(http.HandlerFunc(mock.handler))
	defer trimbleSrv.Close()

	gnssSrv := &servergnss.Server{
		StorageRoot: storageRoot,
		Stations:    map[string]servergnss.StationPolicy{"figueira": {Dir: "Figueira", Token: "tok"}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+shared.ManifestPath, gnssSrv.ManifestHandler)
	mux.HandleFunc("PUT "+shared.UploadPath, gnssSrv.UploadHandler)
	server := httptest.NewServer(mux)
	defer server.Close()

	s, err := NewSyncer(Config{
		ReceiverURL:       trimbleSrv.URL,
		Username:          "admin",
		Password:          "pw",
		Session:           "t04",
		UploadRinex:       true,
		UploadBaseURL:     server.URL,
		StationIdentifier: "figueira",
		UploadToken:       "tok",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	// Seed a stale pending day that has already rotated off the receiver (2025-01-01).
	s.pendingDays["2025-01-01"] = true

	// Brand-new empty server: syncs both 2026-10-01 and 2026-12-22 oldest-first,
	// and drops the rotated-off pending day cleanly.
	if err := s.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("brand-new server reconcile failed: %v", err)
	}
	if s.pendingDays["2025-01-01"] {
		t.Fatal("rotated-off pending day should have been pruned")
	}
	for _, rel := range []string{
		"Figueira/RefData.26/Month.Oct/Day.01/Trim202610010800A.T04",
		"Figueira/RefData.26/Month.Oct/Day.01/Trim202610010800A.zip",
		"Figueira/RefData.26/Month.Dec/Day.22/Trim202612220200A.T04",
		"Figueira/RefData.26/Month.Dec/Day.22/Trim202612220200A.zip",
	} {
		if _, err := os.Stat(filepath.Join(storageRoot, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected stored file %s: %v", rel, err)
		}
	}
}

func TestUploadHTTPClientNoResponseHeaderTimeout(t *testing.T) {
	c := newUploadHTTPClient()
	if c.Timeout != 0 {
		t.Fatalf("upload http client Timeout = %v, want 0 (bounded per-request via context)", c.Timeout)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.Transport)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("upload transport ResponseHeaderTimeout = %v, want 0 so slow WAN PUTs >60s are not prematurely aborted", tr.ResponseHeaderTimeout)
	}
}

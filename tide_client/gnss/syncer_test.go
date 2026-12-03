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
		dir := r.URL.Query().Get("listDirectory")
		m.listHits[dir]++
		if m.scanInProg {
			_, _ = fmt.Fprintf(w, `<directory><path>%s</path><fScanInProg>1</fScanInProg><regfiles>0</regfiles></directory>`, dir)
			return
		}
		// Parse /Internal/<session>/YYYY/MM/DD
		prefix := "/Internal/" + m.session + "/"
		dateStr := strings.ReplaceAll(strings.TrimPrefix(dir, prefix), "/", "-")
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
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(b.String()))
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

func TestSyncer_ReconcileRestartAutoHealAndTruncatedT04(t *testing.T) {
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
			http.Error(w, "simulated power outage", http.StatusInternalServerError)
			return
		}
		gnssSrv.UploadHandler(w, r)
	})
	server := httptest.NewServer(uploadMux)
	defer server.Close()

	// Pre-seed a truncated 10-byte legacy SFTP file on the server to verify auto-healing.
	legacyDir := filepath.Join(storageRoot, "Lagos", "RefData.26", "Month.Dec", "Day.02")
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "NG01202612021400A.T04"), []byte("half-sftp!"), 0644); err != nil {
		t.Fatal(err)
	}

	newTestSyncer := func() *Syncer {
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
			LookbackDays:      5,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return now }
		return s
	}

	// 1. First run with a simulated failure on 2026-12-01 zip (simulating outage mid-backfill).
	failOnce.Store(true)
	s1 := newTestSyncer()
	if err := s1.SyncOnce(context.Background(), true); err == nil {
		t.Fatal("expected error from simulated server failure on 2026-12-01 zip")
	}

	// Verify newest-first ordering: 2026-12-03 08:00Z must have been downloaded before 07:00Z and before 12-02.
	mock.mu.Lock()
	if len(mock.dlHits) < 2 || mock.dlHits[0] != "2026-12-03/NG01202612030800A.T04" {
		t.Fatalf("expected newest hour first, got dlHits=%v", mock.dlHits)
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

	// 2. Simulate full Raspberry Pi restart: brand-new Syncer with empty in-memory cache!
	// Only the failed 2026-12-01 zip should be downloaded and uploaded; everything else is skipped via manifest.
	s2 := newTestSyncer()
	if err := s2.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("post-restart SyncOnce failed: %v", err)
	}
	mock.mu.Lock()
	gotAfterRestart := append([]string(nil), mock.dlHits...)
	mock.dlHits = nil
	mock.mu.Unlock()
	if len(gotAfterRestart) != 1 || gotAfterRestart[0] != "2026-12-01/NG01202612010800A.T04?rinex=3.04" {
		t.Fatalf("expected only missing 12-01 zip after restart, got %v", gotAfterRestart)
	}

	// 3. Subsequent deep sync on same running Syncer skips already-completed past day (2026-12-01) from XML listing.
	mock.mu.Lock()
	beforeList1201 := mock.listHits["/Internal/t04/2026/12/01"]
	mock.mu.Unlock()
	if err := s2.SyncOnce(context.Background(), true); err != nil {
		t.Fatalf("steady-state SyncOnce failed: %v", err)
	}
	mock.mu.Lock()
	afterList1201 := mock.listHits["/Internal/t04/2026/12/01"]
	steadyDls := append([]string(nil), mock.dlHits...)
	mock.mu.Unlock()
	if afterList1201 != beforeList1201 {
		t.Fatalf("expected completed past day 2026-12-01 to be cached, listHits went %d -> %d", beforeList1201, afterList1201)
	}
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
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+shared.ManifestPath, gnssSrv.ManifestHandler)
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
		LookbackDays:      2,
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

	// Receiver reporting fScanInProg=1 must abort cleanly with errReceiverScanning.
	mock.mu.Lock()
	mock.scanInProg = true
	mock.mu.Unlock()
	if err := s.SyncOnce(context.Background(), false); err != errReceiverScanning {
		t.Fatalf("err = %v, want errReceiverScanning", err)
	}
}

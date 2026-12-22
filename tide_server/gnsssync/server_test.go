package gnsssync

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	shared "tide/internal/gnsssync"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeValidZip(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestServer_DisabledReturns503(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, shared.ManifestPath+"?from=2026-12-01&to=2026-12-02", nil)
	w := httptest.NewRecorder()
	s.ManifestHandler(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

func TestServer_AuthAndTokenFallback(t *testing.T) {
	root := t.TempDir()
	s := &Server{
		StorageRoot: root,
		Stations: map[string]StationPolicy{
			"lagos1":     {Dir: "Lagos", Token: ""},
			"santamaria": {Dir: "SantaMaria", Token: "dedicated-secret"},
			"notoken":    {Dir: "NoToken", Token: ""},
		},
		LookupLocalToken: func(id string) (string, bool, error) {
			if id == "lagos1" {
				return "db-sync-token", true, nil
			}
			return "", false, nil
		},
	}

	cases := []struct {
		name    string
		station string
		auth    string
		want    int
	}{
		{"missing headers", "", "", http.StatusUnauthorized},
		{"unknown station", "ghost", "Bearer dedicated-secret", http.StatusUnauthorized},
		{"wrong token", "santamaria", "Bearer wrong", http.StatusUnauthorized},
		{"missing bearer prefix", "santamaria", "dedicated-secret", http.StatusUnauthorized},
		{"dedicated token ok", "santamaria", "Bearer dedicated-secret", http.StatusOK},
		{"db fallback token ok", "lagos1", "Bearer db-sync-token", http.StatusOK},
		{"db fallback wrong token", "lagos1", "Bearer bad", http.StatusUnauthorized},
		{"empty token fail closed", "notoken", "Bearer ", http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, shared.ManifestPath+"?from=2026-12-01&to=2026-12-02", nil)
			if tc.station != "" {
				req.Header.Set(shared.HeaderStationIdentifier, tc.station)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			s.ManifestHandler(w, req)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%q)", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

func TestServer_UploadAndManifestEndToEnd(t *testing.T) {
	root := t.TempDir()
	s := &Server{
		StorageRoot:  root,
		MaxFileBytes: 1 << 20,
		Stations: map[string]StationPolicy{
			"lagos1": {Dir: "Lagos", Token: "tok1"},
		},
	}

	// Pre-populate a truncated legacy SFTP file to confirm idempotent atomic replacement.
	dayDir := filepath.Join(root, "Lagos", "RefData.26", "Month.Dec", "Day.02")
	if err := os.MkdirAll(dayDir, 0755); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(dayDir, "NG01202612021400A.T04")
	if err := os.WriteFile(legacyPath, []byte("short"), 0644); err != nil {
		t.Fatal(err)
	}
	// Hidden temp file should be ignored by manifest.
	if err := os.WriteFile(filepath.Join(dayDir, ".NG01202612021400A.T04.orphan.tmp"), []byte("tmp"), 0644); err != nil {
		t.Fatal(err)
	}

	// 1. Manifest reports legacy short size and ignores .tmp.
	mReq := httptest.NewRequest(http.MethodGet, shared.ManifestPath+"?from=2026-12-01&to=2026-12-02", nil)
	mReq.Header.Set(shared.HeaderStationIdentifier, "lagos1")
	mReq.Header.Set("Authorization", "Bearer tok1")
	mw := httptest.NewRecorder()
	s.ManifestHandler(mw, mReq)
	if mw.Code != http.StatusOK {
		t.Fatalf("manifest status = %d", mw.Code)
	}
	var mf shared.ManifestResponse
	if err := json.Unmarshal(mw.Body.Bytes(), &mf); err != nil {
		t.Fatal(err)
	}
	if len(mf.Files) != 1 || mf.Files["2026-12-02/NG01202612021400A.T04"] != 5 {
		t.Fatalf("unexpected manifest files: %+v", mf.Files)
	}

	// 2. Upload complete T04 atomically replaces truncated file.
	t04Body := bytes.Repeat([]byte("T04DATA"), 500)
	uReq := httptest.NewRequest(http.MethodPut, shared.UploadPath+"?date=2026-12-02&name=NG01202612021400A.T04", bytes.NewReader(t04Body))
	uReq.ContentLength = int64(len(t04Body))
	uReq.Header.Set(shared.HeaderStationIdentifier, "lagos1")
	uReq.Header.Set("Authorization", "Bearer tok1")
	uReq.Header.Set(shared.HeaderContentSHA256, sha256Hex(t04Body))
	uw := httptest.NewRecorder()
	s.UploadHandler(uw, uReq)
	if uw.Code != http.StatusOK {
		t.Fatalf("upload T04 status = %d, body = %q", uw.Code, uw.Body.String())
	}

	gotBytes, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, t04Body) {
		t.Fatal("stored T04 content mismatch")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(legacyPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0644 {
			t.Fatalf("stored T04 perm = %o, want 0644", info.Mode().Perm())
		}
	}

	// 3. Upload valid RINEX zip succeeds.
	zipBody := makeValidZip(t, "IGS000USA_R_20263361400_01H_30S_MO.rnx", []byte("rinex data"))
	zReq := httptest.NewRequest(http.MethodPut, shared.UploadPath+"?date=2026-12-02&name=NG01202612021400A.zip", bytes.NewReader(zipBody))
	zReq.ContentLength = int64(len(zipBody))
	zReq.Header.Set(shared.HeaderStationIdentifier, "lagos1")
	zReq.Header.Set("Authorization", "Bearer tok1")
	zReq.Header.Set(shared.HeaderContentSHA256, sha256Hex(zipBody))
	zw := httptest.NewRecorder()
	s.UploadHandler(zw, zReq)
	if zw.Code != http.StatusOK {
		t.Fatalf("upload zip status = %d, body = %q", zw.Code, zw.Body.String())
	}

	// 4. Manifest now reflects updated T04 size and new zip.
	mw2 := httptest.NewRecorder()
	s.ManifestHandler(mw2, mReq)
	var mf2 shared.ManifestResponse
	if err := json.Unmarshal(mw2.Body.Bytes(), &mf2); err != nil {
		t.Fatal(err)
	}
	if mf2.Files["2026-12-02/NG01202612021400A.T04"] != int64(len(t04Body)) {
		t.Fatalf("manifest T04 size = %d, want %d", mf2.Files["2026-12-02/NG01202612021400A.T04"], len(t04Body))
	}
	if mf2.Files["2026-12-02/NG01202612021400A.zip"] != int64(len(zipBody)) {
		t.Fatalf("manifest zip size = %d, want %d", mf2.Files["2026-12-02/NG01202612021400A.zip"], len(zipBody))
	}
}

func TestServer_UploadRejectionsLeaveNoArtifacts(t *testing.T) {
	root := t.TempDir()
	s := &Server{
		StorageRoot:  root,
		MaxFileBytes: 1024,
		Stations: map[string]StationPolicy{
			"lagos1": {Dir: "Lagos", Token: "tok1"},
		},
	}

	doPut := func(name string, body []byte, sha string, declaredLen int64) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, shared.UploadPath+"?date=2026-12-02&name="+name, bytes.NewReader(body))
		req.ContentLength = declaredLen
		req.Header.Set(shared.HeaderStationIdentifier, "lagos1")
		req.Header.Set("Authorization", "Bearer tok1")
		req.Header.Set(shared.HeaderContentSHA256, sha)
		w := httptest.NewRecorder()
		s.UploadHandler(w, req)
		return w
	}

	// Bad SHA-256 mismatch.
	body := []byte("hello world")
	if w := doPut("NG01202612021400A.T04", body, sha256Hex([]byte("other")), int64(len(body))); w.Code != http.StatusBadRequest {
		t.Fatalf("sha mismatch status = %d, want 400", w.Code)
	}

	// Corrupt ZIP rejected even with matching SHA-256.
	badZip := []byte("not-a-zip-file")
	if w := doPut("NG01202612021400A.zip", badZip, sha256Hex(badZip), int64(len(badZip))); w.Code != http.StatusBadRequest {
		t.Fatalf("corrupt zip status = %d, want 400", w.Code)
	}

	// Oversized file rejected with 413.
	big := bytes.Repeat([]byte("A"), 2048)
	if w := doPut("NG01202612021400A.T04", big, sha256Hex(big), int64(len(big))); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", w.Code)
	}

	// Truncated body (declared > actual) rejected with 400.
	if w := doPut("NG01202612021400A.T04", body, sha256Hex(body), int64(len(body)+10)); w.Code != http.StatusBadRequest {
		t.Fatalf("truncated body status = %d, want 400", w.Code)
	}

	// Active .T0C filename rejected with 400.
	if w := doPut("NG01202612021500A.T0C", body, sha256Hex(body), int64(len(body))); w.Code != http.StatusBadRequest {
		t.Fatalf("active .T0C status = %d, want 400", w.Code)
	}

	// Ensure zero files remain in the day directory.
	dayDir := filepath.Join(root, "Lagos", "RefData.26", "Month.Dec", "Day.02")
	entries, err := os.ReadDir(dayDir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected no leftover files after rejected uploads, got %v", names)
	}
}

func TestServer_CleanupStaleTempFiles(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	s := &Server{
		StorageRoot: root,
		Now:         func() time.Time { return now },
	}

	dir := filepath.Join(root, "Lagos", "RefData.26", "Month.Dec", "Day.02")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}

	oldTmp := filepath.Join(dir, ".NG01202612021400A.T04.old.tmp")
	freshTmp := filepath.Join(dir, ".NG01202612021400A.T04.fresh.tmp")
	realFile := filepath.Join(dir, "NG01202612021400A.T04")

	for _, p := range []string{oldTmp, freshTmp, realFile} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := now.Add(-2 * time.Hour)
	freshTime := now.Add(-10 * time.Minute)
	if err := os.Chtimes(oldTmp, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(realFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(freshTmp, freshTime, freshTime); err != nil {
		t.Fatal(err)
	}

	removed := s.CleanupStaleTempFiles(time.Hour)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(oldTmp); !os.IsNotExist(err) {
		t.Fatal("old temp file was not removed")
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatal("fresh temp file should be kept")
	}
	if _, err := os.Stat(realFile); err != nil {
		t.Fatal("real T04 file should never be removed")
	}
}

func TestServer_UploadMissingContentLengthRejected(t *testing.T) {
	root := t.TempDir()
	s := &Server{
		StorageRoot: root,
		Stations:    map[string]StationPolicy{"lagos1": {Dir: "Lagos", Token: "tok1"}},
	}
	req := httptest.NewRequest(http.MethodPut, shared.UploadPath+"?date=2026-12-02&name=NG01202612021400A.T04", io.NopCloser(bytes.NewReader([]byte("abc"))))
	req.ContentLength = -1
	req.Header.Set(shared.HeaderStationIdentifier, "lagos1")
	req.Header.Set("Authorization", "Bearer tok1")
	req.Header.Set(shared.HeaderContentSHA256, sha256Hex([]byte("abc")))
	w := httptest.NewRecorder()
	s.UploadHandler(w, req)
	if w.Code != http.StatusLengthRequired {
		t.Fatalf("status = %d, want 411", w.Code)
	}
}

func TestServer_TailManifestFindsLatestDateAcrossYearsAndMonths(t *testing.T) {
	root := t.TempDir()
	s := &Server{
		StorageRoot: root,
		Stations:    map[string]StationPolicy{"santamaria": {Dir: "SantaMaria", Token: "tok"}},
	}

	fetchTail := func() shared.ManifestResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, shared.ManifestPath, nil)
		req.Header.Set(shared.HeaderStationIdentifier, "santamaria")
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		s.ManifestHandler(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("tail manifest status = %d, body = %q", w.Code, w.Body.String())
		}
		var out shared.ManifestResponse
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1. Empty station returns empty latest_date and empty files.
	empty := fetchTail()
	if empty.LatestDate != "" || len(empty.Files) != 0 {
		t.Fatalf("empty station tail = %+v, want empty latest_date and files", empty)
	}

	// 2. Populate files across multiple years/months (including Month.Sep vs Month.Dec where
	// lexicographical order differs from calendar order), plus stray files and a newer empty/tmp-only day.
	stationRoot := filepath.Join(root, "SantaMaria")
	write := func(rel, content string) {
		p := filepath.Join(stationRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("hi.txt", "stray")
	write("pack.py", "# stray")
	write("RefData.25/Month.Sep/Day.30/PT03202509300800A.T04", "old-sep")
	write("RefData.26/Month.Sep/Day.10/PT03202609100800A.T04", "sep")
	write("RefData.26/Month.Dec/Day.01/PT03202612010800A.T04", "dec01")
	write("RefData.26/Month.Dec/Day.02/PT03202612020800A.T04", "dec02-t04")
	// Day.03 only has an orphan .tmp file and must NOT be treated as latest_date.
	write("RefData.26/Month.Dec/Day.03/.PT03202612030800A.T04.orphan.tmp", "tmp")

	tail := fetchTail()
	if tail.LatestDate != "2026-12-02" {
		t.Fatalf("LatestDate = %q, want 2026-12-02", tail.LatestDate)
	}
	if tail.From != "2026-12-01" || tail.To != "2026-12-02" {
		t.Fatalf("From/To = %q/%q, want 2026-12-01/2026-12-02", tail.From, tail.To)
	}
	if len(tail.Files) != 2 ||
		tail.Files["2026-12-01/PT03202612010800A.T04"] != int64(len("dec01")) ||
		tail.Files["2026-12-02/PT03202612020800A.T04"] != int64(len("dec02-t04")) {
		t.Fatalf("unexpected tail files: %+v", tail.Files)
	}
}

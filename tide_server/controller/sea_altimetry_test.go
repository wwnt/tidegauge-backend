package controller

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"tide/tide_server/global"

	"github.com/stretchr/testify/require"
)

func TestGetSateAltimetryStaticFiles(t *testing.T) {
	origDir := global.Config.ExternalSea.SateAltimetryDir
	t.Cleanup(func() {
		global.Config.ExternalSea.SateAltimetryDir = origDir
	})

	dir := t.TempDir()
	const sampleJSON = `[{"lat":-10.5,"lon":120.25,"seaLevel":0.42}]`

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err := gzw.Write([]byte(sampleJSON))
	require.NoError(t, err)
	require.NoError(t, gzw.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "2020_01_01.json.gz"), gzBuf.Bytes(), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "1993_01_01.json"), []byte(sampleJSON), 0644))

	global.Config.ExternalSea.SateAltimetryDir = dir

	t.Run("gzip passthrough when client accepts gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName=2020_01_01", nil)
		req.Header.Set("Accept-Encoding", "br, gzip, deflate")
		rec := httptest.NewRecorder()

		GetSateAltimetry(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "gzip", rec.Header().Get("Content-Encoding"))
		require.Equal(t, sateAltimetryCacheControl, rec.Header().Get("Cache-Control"))
		require.Equal(t, "Accept-Encoding", rec.Header().Get("Vary"))

		gzr, err := gzip.NewReader(rec.Body)
		require.NoError(t, err)
		plain, err := io.ReadAll(gzr)
		require.NoError(t, err)
		require.NoError(t, gzr.Close())
		require.Equal(t, sampleJSON, string(plain))
	})

	t.Run("transparent gunzip when client does not accept gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName=2020_01_01", nil)
		rec := httptest.NewRecorder()

		GetSateAltimetry(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Equal(t, sampleJSON, rec.Body.String())
	})

	t.Run("transparent gunzip when client explicitly rejects gzip q=0", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName=2020_01_01", nil)
		req.Header.Set("Accept-Encoding", "gzip;q=0, identity")
		rec := httptest.NewRecorder()

		GetSateAltimetry(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Equal(t, sampleJSON, rec.Body.String())
	})

	t.Run("plain json fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName=1993_01_01", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()

		GetSateAltimetry(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Equal(t, sampleJSON, rec.Body.String())
	})

	t.Run("rejects empty and illegal table names", func(t *testing.T) {
		for _, bad := range []string{"", "../etc/passwd", "2020-01-01", "2020_01_01.json"} {
			req := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName="+bad, nil)
			rec := httptest.NewRecorder()
			GetSateAltimetry(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, "tableName=%q", bad)
		}
	})

	t.Run("returns 404 for unknown table or unconfigured dir", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName=9999_01_01", nil)
		rec := httptest.NewRecorder()
		GetSateAltimetry(rec, req)
		require.Equal(t, http.StatusNotFound, rec.Code)

		global.Config.ExternalSea.SateAltimetryDir = ""
		req2 := httptest.NewRequest(http.MethodGet, "/getSeaLevelList?tableName=2020_01_01", nil)
		rec2 := httptest.NewRecorder()
		GetSateAltimetry(rec2, req2)
		require.Equal(t, http.StatusNotFound, rec2.Code)
	})
}

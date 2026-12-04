package controller

import (
	"compress/gzip"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"tide/internal/common"
	"tide/tide_server/db"
	"tide/tide_server/global"

	"github.com/PuerkitoBio/goquery"
)

const sateAltimetryCacheControl = "public, max-age=2592000, immutable"

func GetSateAltimetry(w http.ResponseWriter, r *http.Request) {
	tn := strings.TrimSpace(r.PathValue("table_name"))
	if tn == "" || common.ContainsIllegalCharacter(tn) {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid altimetry table name")
		return
	}
	dir := strings.TrimSpace(global.Config.ExternalSea.SateAltimetryDir)
	if dir == "" {
		writeProblem(w, http.StatusNotFound, errCodeNotFound, "satellite altimetry data not configured")
		return
	}

	gzPath := filepath.Join(dir, tn+".json.gz")
	if f, err := os.Open(gzPath); err == nil {
		defer func() { _ = f.Close() }()
		serveGzipJSONFile(w, r, f)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		slog.Error("Failed to open satellite altimetry file", "path", gzPath, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to open altimetry data")
		return
	}

	plainPath := filepath.Join(dir, tn+".json")
	f, err := os.Open(plainPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "altimetry dataset not found")
			return
		}
		slog.Error("Failed to open satellite altimetry file", "path", plainPath, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to open altimetry data")
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", sateAltimetryCacheControl)
	if info, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	_, _ = io.Copy(w, f)
}

func serveGzipJSONFile(w http.ResponseWriter, r *http.Request, f *os.File) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", sateAltimetryCacheControl)
	w.Header().Add("Vary", "Accept-Encoding")

	if acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		if info, err := f.Stat(); err == nil {
			w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		}
		_, _ = io.Copy(w, f)
		return
	}

	gz, err := gzip.NewReader(f)
	if err != nil {
		slog.Error("Failed to decode gzip satellite altimetry file", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to decode altimetry data")
		return
	}
	defer func() { _ = gz.Close() }()
	_, _ = io.Copy(w, gz)
}

func acceptsGzip(r *http.Request) bool {
	for _, header := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(header, ",") {
			token, params, _ := strings.Cut(part, ";")
			if !strings.EqualFold(strings.TrimSpace(token), "gzip") {
				continue
			}
			// Reject explicit q=0 (e.g. "gzip;q=0" or "gzip;q=0.0").
			qZero := false
			for _, param := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(param, "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
						qZero = true
					}
				}
			}
			if !qZero {
				return true
			}
		}
	}
	return false
}

func GetSeaLevel(w http.ResponseWriter, _ *http.Request) {
	ss, err := db.GetSeaLevel()
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query sea level data")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(ss))
}

func GetGlossDataList(w http.ResponseWriter, _ *http.Request) {
	ss, err := db.GetGlossData()
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query GLOSS stations")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(ss))
}

func GetSonelDataList(w http.ResponseWriter, _ *http.Request) {
	ds, err := db.GetSonelData()
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query SONEL stations")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(ds))
}

func GetPsmslDataList(w http.ResponseWriter, _ *http.Request) {
	ds, err := db.GetPsmslData()
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query PSMSL stations")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(ds))
}

func IOCHistory(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.PathValue("code"))
	if code == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "station code is required")
		return
	}
	// 本接口无需登录。code 必须转义后再拼进 URL，否则调用方可以借它给第三方站点追加任意
	// 查询参数；请求绑定到入站请求的 context 并带超时，客户端断开或对端挂起时不会一直占着。
	iocURL := "https://www.ioc-sealevelmonitoring.org/bgraph.php?code=" + url.QueryEscape(code) + "&output=tab&period=0.5"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, iocURL, nil)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station code")
		return
	}
	resp, err := getExternalHTTPClient().Do(req)
	if err != nil {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to query IOC service")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "IOC service returned non-200 status")
		return
	}
	doc, err := goquery.NewDocumentFromReader(resp.Body)
	if err != nil {
		writeProblem(w, http.StatusBadGateway, errCodeUpstreamError, "failed to parse IOC response")
		return
	}

	const headerRows = 2
	tr := doc.Find("tr")
	// goquery 的 Slice 不做越界检查，行数不足（未知站点代码、页面改版）时先行返回。
	if tr.Length() <= headerRows {
		writeJSON(w, http.StatusOK, [][2]string{})
		return
	}
	radIdx := 0
	tr.Eq(1).Children().Each(func(i int, selection *goquery.Selection) {
		if strings.Contains(selection.Text(), "rad") {
			radIdx = i
		}
	})
	if radIdx == 0 {
		writeJSON(w, http.StatusOK, [][2]string{})
		return
	}

	// remove 2 row header
	tr = tr.Slice(headerRows, goquery.ToEnd)
	if tr.Size() > 30 {
		tr = tr.Slice(-30, goquery.ToEnd)
	}

	data := make([][2]string, 0, tr.Size())
	tr.Each(func(_ int, selection *goquery.Selection) {
		td := selection.Children()
		data = append(data, [2]string{td.Eq(0).Text(), td.Eq(radIdx).Text()})
	})
	writeJSON(w, http.StatusOK, data)
}

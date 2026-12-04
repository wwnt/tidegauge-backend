package controller

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"tide/internal/gnsssync"
	"tide/tide_server/auth"

	"github.com/stretchr/testify/require"
)

func TestValidateAdminMiddleware_ForbiddenForNonAdmin(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withRequestUser(req, "user01", auth.User{
		UserBaseInfo:  auth.UserBaseInfo{Username: "user01"},
		UserAuthority: auth.UserAuthority{Role: auth.NormalUser},
	})

	w := httptest.NewRecorder()
	h := validateAdminMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(w, req)

	requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
}

func TestValidateLiveSnapshotMiddleware_ForbiddenForNormalUserWithoutLiveCamera(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withRequestUser(req, "user01", auth.User{
		UserBaseInfo:  auth.UserBaseInfo{Username: "user01"},
		UserAuthority: auth.UserAuthority{Role: auth.NormalUser, LiveCamera: false},
	})

	w := httptest.NewRecorder()
	h := validateLiveSnapshotMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(w, req)

	requireProblem(t, w, http.StatusForbidden, errCodeForbidden)
}

func TestValidateLiveSnapshotMiddleware_AllowsNormalUserWithLiveCamera(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = withRequestUser(req, "user01", auth.User{
		UserBaseInfo:  auth.UserBaseInfo{Username: "user01"},
		UserAuthority: auth.UserAuthority{Role: auth.NormalUser, LiveCamera: true},
	})

	w := httptest.NewRecorder()
	h := validateLiveSnapshotMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
}

func TestLimitRequestBodyMiddleware_ExemptsGnssUploadPath(t *testing.T) {
	bigPayload := bytes.Repeat([]byte("x"), maxRequestBodyBytes+4096)

	readAll := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		if n != int64(len(bigPayload)) {
			http.Error(w, "short read", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	h := limitRequestBodyMiddleware(readAll)

	// Normal route is capped at maxRequestBodyBytes (1 MiB).
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/stations", bytes.NewReader(bigPayload)))
	require.Equal(t, http.StatusRequestEntityTooLarge, w1.Code)

	// GNSS file upload path bypasses the 1 MiB cap (handler enforces max_file_mb).
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, httptest.NewRequest(http.MethodPut, gnsssync.UploadPath+"?date=2026-12-02&name=NG01202612021400A.T04", bytes.NewReader(bigPayload)))
	require.Equal(t, http.StatusOK, w2.Code)
}

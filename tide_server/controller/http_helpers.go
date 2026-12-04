package controller

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// ProblemDetail implements RFC 9457 (Problem Details for HTTP APIs).
type ProblemDetail struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
	Code   string `json:"code,omitempty"`
}

const (
	errCodeInvalidRequest          = "invalid_request"
	errCodePayloadTooLarge         = "payload_too_large"
	errCodeUnauthorized            = "unauthorized"
	errCodeInvalidCredentials      = "invalid_credentials"
	errCodeForbidden               = "forbidden"
	errCodeAccountDisabled         = "account_disabled"
	errCodeNotFound                = "not_found"
	errCodeStationIdentifierExists = "station_identifier_exists"
	errCodeUsernameExists          = "username_exists"
	errCodeUpstreamStationReadonly = "upstream_station_readonly"
	errCodeStationOffline          = "station_offline"
	errCodeUpstreamError           = "upstream_error"
	errCodeInternal                = "internal_error"
)

func writeJSON(w http.ResponseWriter, code int, obj any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if obj == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(obj)
}

func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ProblemDetail{
		Type:   "about:blank",
		Title:  http.StatusText(status),
		Status: status,
		Detail: detail,
		Code:   code,
	})
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func nonNilMap[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return map[K]V{}
	}
	return m
}

func readJSON(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	return decoder.Decode(dst)
}

func readJSONOrProblem(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := readJSON(r, dst); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeProblem(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge, "request body exceeds size limit")
			return false
		}
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid JSON request body")
		return false
	}
	return true
}

func readOptionalJSONOrProblem(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	if err := readJSON(r, dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeProblem(w, http.StatusRequestEntityTooLarge, errCodePayloadTooLarge, "request body exceeds size limit")
			return false
		}
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid JSON request body")
		return false
	}
	return true
}

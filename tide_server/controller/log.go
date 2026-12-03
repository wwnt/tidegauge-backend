package controller

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"tide/internal/custype"
	"tide/tide_server/auth"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

func ListStatusEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := db.StatusEventFilter{
		ItemName: q.Get("item_name"),
		Scope:    q.Get("scope"),
		IsAdmin:  requestRole(r) >= auth.Admin,
		Username: requestUsername(r),
	}

	if filter.Scope != "" && filter.Scope != "all" && filter.Scope != "station" && filter.Scope != "item" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if raw := q.Get("station_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		filter.StationId = id
	}
	if raw := q.Get("start"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		filter.Start = custype.UnixMs(n)
	}
	if raw := q.Get("end"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		filter.End = custype.UnixMs(n)
	}
	if raw := q.Get("before"); raw != "" {
		tsStr, seqStr, ok := strings.Cut(raw, ":")
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ts, err1 := strconv.ParseInt(tsStr, 10, 64)
		seq, err2 := strconv.ParseInt(seqStr, 10, 64)
		if err1 != nil || err2 != nil || seq <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		filter.BeforeChangedAt = custype.UnixMs(ts)
		filter.BeforeSeq = seq
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		filter.Limit = n
	}

	page, err := db.QueryStatusEvents(filter)
	if err != nil {
		slog.Error("Failed to query status events", "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func ListStatusIntervals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stationId, err := uuid.Parse(q.Get("station_id"))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	itemName := q.Get("item_name")

	var start, end custype.UnixMs
	if raw := q.Get("start"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		start = custype.UnixMs(n)
	}
	if raw := q.Get("end"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		end = custype.UnixMs(n)
	}

	if requestRole(r) < auth.Admin {
		username := requestUsername(r)
		if itemName != "" {
			if !authorization.CheckPermission(username, stationId, itemName) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		} else {
			perms, err := authorization.GetPermissions(username)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if len(perms[stationId]) == 0 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
	}

	intervals, err := db.QueryStatusIntervals(stationId, itemName, start, end)
	if err != nil {
		slog.Error("Failed to query status intervals", "station_id", stationId, "item_name", itemName, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, intervals)
}

func ListItemStatusLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pageNum := uint(1)
	if raw := q.Get("page_num"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || n < 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pageNum = uint(n)
	}
	pageSize := uint(20)
	if raw := q.Get("page_size"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || n < 1 || n > 100 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pageSize = uint(n)
	}

	ds, err := db.PagedItemStatusLogs(pageNum, pageSize)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, ds)
}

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
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "scope must be one of all, station, or item")
		return
	}
	if raw := q.Get("station_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
			return
		}
		filter.StationId = id
	}
	if raw := q.Get("start"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid start timestamp")
			return
		}
		filter.Start = custype.UnixMs(n)
	}
	if raw := q.Get("end"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid end timestamp")
			return
		}
		filter.End = custype.UnixMs(n)
	}
	if raw := q.Get("before"); raw != "" {
		tsStr, seqStr, ok := strings.Cut(raw, ":")
		if !ok {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid before cursor")
			return
		}
		ts, err1 := strconv.ParseInt(tsStr, 10, 64)
		seq, err2 := strconv.ParseInt(seqStr, 10, 64)
		if err1 != nil || err2 != nil || seq <= 0 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid before cursor")
			return
		}
		filter.BeforeChangedAt = custype.UnixMs(ts)
		filter.BeforeSeq = seq
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "limit must be between 1 and 100")
			return
		}
		filter.Limit = n
	}

	page, err := db.QueryStatusEvents(filter)
	if err != nil {
		slog.Error("Failed to query status events", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query status events")
		return
	}
	page.Items = nonNilSlice(page.Items)
	writeJSON(w, http.StatusOK, page)
}

func ListStatusIntervals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stationID, err := uuid.Parse(q.Get("station_id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}
	itemName := q.Get("item_name")

	var start, end custype.UnixMs
	if raw := q.Get("start"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid start timestamp")
			return
		}
		start = custype.UnixMs(n)
	}
	if raw := q.Get("end"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid end timestamp")
			return
		}
		end = custype.UnixMs(n)
	}

	if requestRole(r) < auth.Admin {
		username := requestUsername(r)
		if itemName != "" {
			if !authorization.CheckPermission(username, stationID, itemName) {
				writeProblem(w, http.StatusForbidden, errCodeForbidden, "no permission to access this item")
				return
			}
		} else {
			perms, err := authorization.GetPermissions(username)
			if err != nil {
				writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to check permissions")
				return
			}
			if len(perms[stationID]) == 0 {
				writeProblem(w, http.StatusForbidden, errCodeForbidden, "no permission to access this station")
				return
			}
		}
	}

	intervals, err := db.QueryStatusIntervals(stationID, itemName, start, end)
	if err != nil {
		slog.Error("Failed to query status intervals", "station_id", stationID, "item_name", itemName, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query status intervals")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(intervals))
}

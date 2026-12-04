package controller

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"tide/internal/custype"
	"tide/tide_server/auth"
	"tide/tide_server/db"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
)

func normalizeStationResponse(s db.Station) db.Station {
	if len(s.Cameras) == 0 || string(s.Cameras) == "null" {
		s.Cameras = json.RawMessage("[]")
	}
	return s
}

func ListStations(w http.ResponseWriter, _ *http.Request) {
	stations, err := db.GetStations()
	if err != nil {
		slog.Error("Failed to get stations list", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to list stations")
		return
	}
	stations = nonNilSlice(stations)
	for i := range stations {
		stations[i] = normalizeStationResponse(stations[i])
	}
	writeJSON(w, http.StatusOK, stations)
}

type stationWriteRequest struct {
	Identifier string          `json:"identifier"`
	Name       string          `json:"name"`
	Location   json.RawMessage `json:"location,omitempty"`
	Partner    json.RawMessage `json:"partner,omitempty"`
}

func CreateStation(w http.ResponseWriter, r *http.Request) {
	var req stationWriteRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	req.Identifier = strings.TrimSpace(req.Identifier)
	if req.Identifier == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "station identifier is required")
		return
	}
	station := db.Station{
		Identifier: req.Identifier,
		Name:       strings.TrimSpace(req.Name),
		Location:   req.Location,
		Partner:    req.Partner,
	}

	editMu.Lock()
	defer editMu.Unlock()
	if err := db.EditStation(&station); err != nil {
		if errors.Is(err, db.ErrStationIdentifierExists) {
			writeProblem(w, http.StatusConflict, errCodeStationIdentifierExists, "station identifier already exists")
			return
		}
		slog.Error("Failed to create station", "identifier", station.Identifier, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to create station")
		return
	}
	saved, err := db.GetStationByID(station.Id)
	if err != nil {
		slog.Error("Failed to reload created station", "station_id", station.Id, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to reload created station")
		return
	}
	bumpConfigAndNotify()
	if !saved.Upstream { // Only sync local stations for temporary v1 relay
		hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncStation, Body: saved}, nil)
	}
	writeJSON(w, http.StatusCreated, normalizeStationResponse(saved))
}

func UpdateStation(w http.ResponseWriter, r *http.Request) {
	stationID, err := uuid.Parse(r.PathValue("station_id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}
	var req stationWriteRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	station := db.Station{
		Id:         stationID,
		Identifier: strings.TrimSpace(req.Identifier),
		Name:       strings.TrimSpace(req.Name),
		Location:   req.Location,
		Partner:    req.Partner,
	}

	editMu.Lock()
	defer editMu.Unlock()
	if err := db.EditStation(&station); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "station not found")
			return
		}
		slog.Error("Failed to update station", "station_id", stationID, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update station")
		return
	}
	saved, err := db.GetStationByID(stationID)
	if err != nil {
		slog.Error("Failed to reload updated station", "station_id", stationID, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to reload updated station")
		return
	}
	bumpConfigAndNotify()
	if !saved.Upstream {
		hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncStation, Body: saved}, nil)
	}
	writeJSON(w, http.StatusOK, normalizeStationResponse(saved))
}

func DeleteStation(w http.ResponseWriter, r *http.Request) {
	stationID, err := uuid.Parse(r.PathValue("station_id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}

	editMu.Lock()
	defer editMu.Unlock()

	// Can only delete local stations.
	n, err := db.DelLocalStation(stationID)
	if err != nil {
		slog.Error("Failed to delete local station", "station_id", stationID, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to delete station")
		return
	}
	if n > 0 {
		// Disconnect both new syncstation and legacy v1 connections so deleted station stops writing.
		if value, ok := recvConnections.Load(stationID); ok {
			_ = value.(*yamux.Session).Close()
		}
		if stationServer != nil {
			stationServer.Disconnect(stationID)
		}
		bumpConfigAndNotify()
		hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelUpstreamStation, Body: stationID}, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

func ListDevices(w http.ResponseWriter, r *http.Request) {
	var stationID uuid.UUID
	if raw := r.URL.Query().Get("station_id"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
			return
		}
		stationID = parsed
	}
	devices, err := db.GetDevices(stationID)
	if err != nil {
		slog.Error("Failed to get devices", "station_id", stationID, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to list devices")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(devices))
}

type updateDeviceRequest struct {
	Specs           json.RawMessage `json:"specs"`
	LastMaintenance custype.UnixMs  `json:"last_maintenance"`
}

func UpdateDevice(w http.ResponseWriter, r *http.Request) {
	stationID, err := uuid.Parse(r.PathValue("station_id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "device name is required")
		return
	}
	var req updateDeviceRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}

	editMu.Lock()
	defer editMu.Unlock()

	// Can only edit local stations.
	if up, err := db.IsUpstreamStation(stationID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "station not found")
		} else {
			slog.Error("Failed to look up station for device edit", "station_id", stationID, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load station")
		}
		return
	} else if up {
		writeProblem(w, http.StatusForbidden, errCodeUpstreamStationReadonly, "cannot modify devices on an upstream station")
		return
	}

	device := db.Device{
		StationId:       stationID,
		Name:            name,
		Specs:           req.Specs,
		LastMaintenance: req.LastMaintenance,
	}
	if err := db.EditDevice(device); err != nil {
		slog.Error("Failed to edit device", "device", device.Name, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update device")
		return
	}
	bumpConfigAndNotify()
	hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncDevice, Body: device}, nil)
	writeJSON(w, http.StatusOK, device)
}

func ListDeviceRecords(w http.ResponseWriter, _ *http.Request) {
	deviceRecords, err := db.GetDeviceRecords()
	if err != nil {
		slog.Error("Failed to get device records", "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to list device records")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(deviceRecords))
}

type createDeviceRecordRequest struct {
	StationId  uuid.UUID `json:"station_id"`
	DeviceName string    `json:"device_name"`
	Record     string    `json:"record"`
}

func CreateDeviceRecord(w http.ResponseWriter, r *http.Request) {
	var req createDeviceRecordRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}
	req.DeviceName = strings.TrimSpace(req.DeviceName)
	if req.StationId == uuid.Nil || req.DeviceName == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "station_id and device_name are required")
		return
	}
	if up, err := db.IsUpstreamStation(req.StationId); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "station not found")
		} else {
			slog.Error("Failed to look up station for device record create", "station_id", req.StationId, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load station")
		}
		return
	} else if up {
		writeProblem(w, http.StatusForbidden, errCodeUpstreamStationReadonly, "cannot add device records to an upstream station")
		return
	}

	dr := db.DeviceRecord{
		StationId:  req.StationId,
		DeviceName: req.DeviceName,
		Record:     req.Record,
	}
	editMu.Lock()
	defer editMu.Unlock()
	if err := db.EditDeviceRecord(&dr); err != nil {
		slog.Error("Failed to create device record", "station_id", dr.StationId, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to create device record")
		return
	}
	bumpConfigAndNotify()
	hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgEditDeviceRecord, Body: dr}, nil)
	writeJSON(w, http.StatusCreated, dr)
}

type updateDeviceRecordRequest struct {
	Record string `json:"record"`
}

func UpdateDeviceRecord(w http.ResponseWriter, r *http.Request) {
	recordID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid device record id")
		return
	}
	var req updateDeviceRecordRequest
	if !readJSONOrProblem(w, r, &req) {
		return
	}

	editMu.Lock()
	defer editMu.Unlock()

	if up, err := db.IsUpstreamDeviceRecord(recordID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "device record not found")
		} else {
			slog.Error("Failed to look up device record", "device_record_id", recordID, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load device record")
		}
		return
	} else if up {
		writeProblem(w, http.StatusForbidden, errCodeUpstreamStationReadonly, "cannot modify device records on an upstream station")
		return
	}

	dr := db.DeviceRecord{
		Id:     recordID,
		Record: req.Record,
	}
	if err := db.EditDeviceRecord(&dr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeProblem(w, http.StatusNotFound, errCodeNotFound, "device record not found")
			return
		}
		slog.Error("Failed to update device record", "device_record_id", recordID, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to update device record")
		return
	}
	bumpConfigAndNotify()
	hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgEditDeviceRecord, Body: dr}, nil)
	writeJSON(w, http.StatusOK, dr)
}

func ListItems(w http.ResponseWriter, r *http.Request) {
	var stationID uuid.UUID
	if raw := r.URL.Query().Get("station_id"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
			return
		}
		stationID = parsed
	}

	items, err := db.GetItems(stationID)
	if err != nil {
		slog.Error("Failed to get items", "station_id", stationID, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to list items")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(items))
}

func DataHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var start, end int64
	if raw := q.Get("start"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid start timestamp")
			return
		}
		start = v
	}
	if raw := q.Get("end"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid end timestamp")
			return
		}
		end = v
	}

	if rawItemID := q.Get("item_id"); rawItemID != "" {
		itemID, err := strconv.Atoi(rawItemID)
		if err != nil || itemID <= 0 {
			writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid item_id")
			return
		}
		item, err := db.GetItemByID(itemID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeProblem(w, http.StatusNotFound, errCodeNotFound, "item not found")
			} else {
				writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to load item")
			}
			return
		}
		if requestRole(r) < auth.Admin {
			if !authorization.CheckPermission(requestUsername(r), item.StationId, item.Name) {
				writeProblem(w, http.StatusForbidden, errCodeForbidden, "no permission to access this item")
				return
			}
		}
		ds, err := db.GetDataHistoryByItemID(itemID, custype.UnixMs(start), custype.UnixMs(end))
		if err != nil {
			slog.Error("Failed to get data history by item_id", "item_id", itemID, "error", err)
			writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query data history")
			return
		}
		writeJSON(w, http.StatusOK, nonNilSlice(ds))
		return
	}

	itemName := q.Get("item_name")
	if itemName == "" {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "item_id or (station_id and item_name) is required")
		return
	}
	stationID, err := uuid.Parse(q.Get("station_id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, errCodeInvalidRequest, "invalid station_id")
		return
	}

	if requestRole(r) < auth.Admin {
		if !authorization.CheckPermission(requestUsername(r), stationID, itemName) {
			writeProblem(w, http.StatusForbidden, errCodeForbidden, "no permission to access this item")
			return
		}
	}

	ds, err := db.GetDataHistory(stationID, itemName, custype.UnixMs(start), custype.UnixMs(end))
	if err != nil {
		slog.Error("Failed to get data history", "station_id", stationID, "item_name", itemName, "error", err)
		writeProblem(w, http.StatusInternalServerError, errCodeInternal, "failed to query data history")
		return
	}
	writeJSON(w, http.StatusOK, nonNilSlice(ds))
}

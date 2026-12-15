package controller

import (
	"encoding/json"
	"io"
	"log/slog"
	"time"

	"tide/internal/common"
	"tide/internal/custype"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

const (
	kMsgSyncStation           = "SyncStation"
	kMsgSyncStationCannotEdit = "SyncStationCannotEdit"
	kMsgDelUpstreamStation    = "DelUpstreamStation"
	kMsgSyncDevice            = "SyncDevice"
	kMsgDelDevice             = "DelDevice"
	kMsgSyncItem              = "SyncItem"
	kMsgDelItem               = "DelItem"
	kMsgEditDeviceRecord      = "EditDeviceRecord"
	kMsgUpdateAvailable       = "update_available"
	kMsgUpdateStationStatus   = "UpdateStationStatus"
	kMsgMissItemStatus        = "MissItemStatus"
	kMsgUpdateItemStatus      = "UpdateItemStatus"
	kMsgStatusEvent           = "StatusEvent"
	kMsgResync                = "Resync"
	kMsgMissData              = "MissData"
	kMsgData                  = "data"
	kMsgDataGpio              = "data_gpio"
)

type forwardDataStruct struct {
	Type string
	common.StationItemStruct
	common.DataTimeStruct
}

type StatusEventBody struct {
	Seq        int64          `json:"seq"`
	StationId  uuid.UUID      `json:"station_id"`
	Identifier string         `json:"identifier"`
	ItemName   string         `json:"item_name"`
	Status     common.Status  `json:"status"`
	Detail     string         `json:"detail"`
	ChangedAt  custype.UnixMs `json:"changed_at"`
}

type SendMsgStruct struct {
	Type string `json:"type"`
	Body any    `json:"body"`
}

type RcvMsgStruct struct {
	Type string          `json:"type"`
	Body json.RawMessage `json:"body"`
}

func updateStationStatusAndBroadcast(stationId uuid.UUID, identifier string, status common.Status) (ok bool) {
	now := time.Now().Truncate(time.Millisecond)
	res, err := db.Ingest(nil, []db.IngestStatusEvent{{
		StationID: stationId,
		ItemName:  "",
		ChangedAt: now,
		Status:    status,
	}}, nil, nil)
	if err != nil {
		slog.Error("Failed to update station status", "station_id", stationId, "status", status, "error", err)
		return false
	}
	publishIngestResult(res, map[uuid.UUID]string{stationId: identifier}, ingestPublishOpts{})
	return true
}

const (
	connTypeWebBrowser = 1 << iota
	connTypeSyncData
	connTypeSyncConfig
	connTypeAny = -1
)

// jsonWriter returns a write function that JSON-encodes values to w.
func jsonWriter(w io.Writer) func(any) error {
	return func(val any) error {
		b, err := json.Marshal(val)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}
}

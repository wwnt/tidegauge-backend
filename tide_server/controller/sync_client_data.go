package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"

	"tide/internal/common"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

func syncDataClient(conn net.Conn) {
	decoder := json.NewDecoder(conn)

	var err error
	for {
		var msg forwardDataStruct
		if err = decoder.Decode(&msg); err != nil {
			if err != io.EOF && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "use of closed network connection") {
				slog.Error("Failed to decode sync data message", "error", err)
			}
			break
		}

		res, err := db.Ingest([]db.IngestPoint{{
			StationID:  msg.StationId,
			ItemName:   msg.ItemName,
			RecordedAt: msg.Millisecond.ToTime(),
			Value:      msg.Value,
			IsGPIO:     msg.Type == kMsgDataGpio,
		}}, nil, nil, nil)
		if err != nil {
			slog.Error("Failed to save data history", "station_id", msg.StationId, "item_name", msg.ItemName, "error", err)
			return
		}
		if len(res.DataPoints) > 0 {
			if msg.Type == kMsgMissData {
				hub.Publish(BrokerMissingData, msg, msg.StationItemStruct)
			} else {
				hub.Publish(BrokerData, msg, msg.StationItemStruct)
			}
			if feedNotifier != nil {
				feedNotifier.Notify()
			}
		}
	}
}

func fillMissDataClient(conn net.Conn) (retOk bool) {
	encoder := json.NewEncoder(conn)
	decoder := json.NewDecoder(conn)

	var permissions common.UUIDStringsMap
	err := decoder.Decode(&permissions)
	if err != nil {
		slog.Error("Failed to decode permissions", "error", err)
		return
	}
	var stationsItemsLatest = make(map[uuid.UUID]common.StringMsecMap)
	for stationId, items := range permissions {
		var itemsLatest = make(common.StringMsecMap)
		for _, itemName := range items {
			itemsLatest[itemName] = 0
		}
		err = db.GetItemsLatest(stationId, itemsLatest)
		if err != nil {
			slog.Error("Failed to get items latest timestamps", "station_id", stationId, "error", err)
			return
		}
		stationsItemsLatest[stationId] = itemsLatest
	}

	if err = encoder.Encode(stationsItemsLatest); err != nil {
		slog.Error("Failed to encode stations items latest", "error", err)
		return
	}

	var stationsMissData map[uuid.UUID]map[string][]common.DataTimeStruct
	err = decoder.Decode(&stationsMissData)
	if err != nil {
		slog.Error("Failed to decode stations miss data", "error", err)
		return
	}

	var points []db.IngestPoint
	for stationId, missData := range stationsMissData {
		for itemName, ds := range missData {
			slog.Debug("Processing miss data", "item_name", itemName, "data_count", len(ds))
			for _, data := range ds {
				points = append(points, db.IngestPoint{
					StationID:  stationId,
					ItemName:   itemName,
					RecordedAt: data.Millisecond.ToTime(),
					Value:      data.Value,
				})
			}
		}
	}
	res, err := db.Ingest(points, nil, nil, nil)
	if err != nil {
		slog.Error("Failed to save miss data history", "error", err)
		return
	}
	publishIngestResult(res, nil, ingestPublishOpts{Delayed: true, DataBackfill: true})
	return true
}

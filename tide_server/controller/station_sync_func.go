package controller

import (
	"encoding/json"
	"log/slog"

	"tide/internal/common"
	"tide/internal/custype"
	"tide/tide_server/db"

	"github.com/google/uuid"
)

func SyncStationInfo(stationId uuid.UUID, info common.StationInfoStruct) (retOk bool, changed bool) {
	var err error

	var (
		oldItems   = make(map[string]db.Item)
		newItems   = make(map[string]db.Item)
		oldDevices = make(map[string]bool)
	)

	if ds, err := db.GetDevices(stationId); err != nil {
		slog.Error("Failed to get devices for station", "station_id", stationId, "error", err)
		return
	} else {
		for _, device := range ds {
			oldDevices[device.Name] = false
		}
	}

	if items, err := db.GetItems(stationId); err != nil {
		slog.Error("Failed to get items for station", "station_id", stationId, "error", err)
		return
	} else {
		for _, item := range items {
			oldItems[item.Name] = item
		}
	}

	for deviceName, items := range info.Devices {
		if _, ok := oldDevices[deviceName]; !ok {
			var device = db.Device{StationId: stationId, Name: deviceName}
			if err = db.EditDevice(device); err != nil {
				slog.Error("Failed to add device", "station_id", stationId, "device_name", deviceName, "error", err)
				return
			}
			changed = true
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncDevice, Body: device}, nil)
		} else {
			oldDevices[deviceName] = true
		}
		for itemType, itemName := range items {
			newItems[itemName] = db.Item{Type: itemType, DeviceName: deviceName}
		}
	}

	for deviceName, keep := range oldDevices {
		if !keep {
			if n, err := db.DelDevice(stationId, deviceName); err != nil {
				slog.Error("Failed to delete device", "station_id", stationId, "device_name", deviceName, "error", err)
				return
			} else if n > 0 {
				changed = true
			}
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelDevice, Body: db.Device{StationId: stationId, Name: deviceName}}, nil)
		}
	}

	for itemName := range oldItems {
		if _, ok := newItems[itemName]; !ok {
			if n, err := db.DelItem(stationId, itemName); err != nil {
				slog.Error("Failed to delete item", "station_id", stationId, "item_name", itemName, "error", err)
				return
			} else if n > 0 {
				changed = true
			}
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelItem, Body: db.Item{StationId: stationId, Name: itemName}}, nil)
		}
	}
	var numNewItems int
	for itemName, newItemInfo := range newItems {
		oldItemInfo, ok := oldItems[itemName]
		if !ok {
			numNewItems++
		}
		if !ok || oldItemInfo.DeviceName != newItemInfo.DeviceName || oldItemInfo.Type != newItemInfo.Type {
			item := db.Item{StationId: stationId, Name: itemName, Type: newItemInfo.Type, DeviceName: newItemInfo.DeviceName}
			if err = db.EditItem(item); err != nil {
				slog.Error("Failed to edit item", "station_id", stationId, "item_name", itemName, "error", err)
				return
			}
			changed = true
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncItem, Body: item}, nil)
		}
	}
	if numNewItems > 0 {
		hub.BroadcastAddItems()
	}

	if camerasJson, err := json.Marshal(info.Cameras); err != nil {
		slog.Error("Failed to marshal cameras JSON", "station_id", stationId, "error", err)
		return
	} else {
		if n, err := db.SyncStationCannotEdit(stationId, camerasJson); err != nil {
			slog.Error("Failed to sync station cameras", "station_id", stationId, "error", err)
			return
		} else if n > 0 {
			changed = true
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncStationCannotEdit, Body: db.Station{Id: stationId, Cameras: camerasJson}}, nil)
		}
	}
	return true, changed
}

func WriteItemsLatest(encoder *json.Encoder, stationId uuid.UUID, devices map[string]map[string]string) (retOk bool) {
	var itemsLatest = make(common.StringMsecMap)
	for _, items := range devices {
		for _, itemName := range items {
			itemsLatest[itemName] = 0
		}
	}
	err := db.GetItemsLatest(stationId, itemsLatest)
	if err != nil {
		slog.Error("Failed to get items latest timestamps", "station_id", stationId, "error", err)
		return
	}
	slog.Debug("Retrieved latest timestamps for all items", "station_id", stationId, "item_count", len(itemsLatest))
	if err = encoder.Encode(itemsLatest); err != nil {
		slog.Error("Failed to encode items latest timestamps", "station_id", stationId, "error", err)
		return
	}
	return true
}

func WriteLatestStatusLogRowId(encoder *json.Encoder, stationId uuid.UUID) (retOk bool) {
	latestStatusLogRowId, err := db.GetLatestStatusLogRowId(stationId)
	if err != nil {
		slog.Error("Failed to get latest status log row ID", "station_id", stationId, "error", err)
		return
	}
	slog.Debug("Retrieved latest status log row ID", "station_id", stationId, "row_id", latestStatusLogRowId)
	if err = encoder.Encode(latestStatusLogRowId); err != nil {
		slog.Error("Failed to encode latest status log row ID", "station_id", stationId, "error", err)
		return
	}
	return true
}

func ReadMissData(decoder *json.Decoder, stationId uuid.UUID) (retOk bool) {
	var missData map[string][]common.DataTimeStruct
	err := decoder.Decode(&missData)
	if err != nil {
		slog.Error("Failed to decode miss data", "station_id", stationId, "error", err)
		return
	}

	var points []db.IngestPoint
	for itemName, ds := range missData {
		slog.Debug("Processing miss data", "station_id", stationId, "item_name", itemName, "data_count", len(ds))
		for _, dataTime := range ds {
			points = append(points, db.IngestPoint{
				StationID:  stationId,
				ItemName:   itemName,
				RecordedAt: dataTime.Millisecond.ToTime(),
				Value:      dataTime.Value,
			})
		}
	}
	res, err := db.Ingest(points, nil, nil, nil)
	if err != nil {
		slog.Error("Failed to save miss data history", "station_id", stationId, "error", err)
		return
	}
	publishIngestResult(res, nil, ingestPublishOpts{Delayed: true, DataBackfill: true})
	return true
}

func ReadMissStatusLogs(decoder *json.Decoder, stationId uuid.UUID) (retOk bool) {
	var missStatusLogs []common.RowIdItemStatusStruct
	err := decoder.Decode(&missStatusLogs)
	if err != nil {
		slog.Error("Failed to decode miss status logs", "station_id", stationId, "error", err)
		return
	}
	slog.Debug("Processing miss status logs", "station_id", stationId, "log_count", len(missStatusLogs))

	events := make([]db.IngestStatusEvent, 0, len(missStatusLogs))
	for _, statusLog := range missStatusLogs {
		events = append(events, db.IngestStatusEvent{
			StationID: stationId,
			ItemName:  statusLog.ItemName,
			ChangedAt: statusLog.ChangedAt.ToTime(),
			Status:    statusLog.Status,
		})
	}
	res, err := db.Ingest(nil, events, nil, nil)
	if err != nil {
		slog.Error("Failed to save item status logs", "station_id", stationId, "error", err)
		return
	}

	for _, ev := range res.StatusEvents {
		hub.Publish(BrokerConfig, SendMsgStruct{
			Type: kMsgMissItemStatus,
			Body: common.FullItemStatusStruct{
				StationId: ev.StationID,
				RowIdItemStatusStruct: common.RowIdItemStatusStruct{
					RowId: ev.Seq,
					ItemStatusStruct: common.ItemStatusStruct{
						ItemName:           ev.ItemName,
						StatusChangeStruct: common.StatusChangeStruct{Status: ev.Status, ChangedAt: custype.ToUnixMs(ev.ChangedAt)},
					},
				},
			},
		}, nil)
	}
	for _, ev := range res.AppliedStatuses {
		hub.Publish(BrokerStatusEvent, SendMsgStruct{
			Type: kMsgStatusEvent,
			Body: StatusEventBody{
				Seq:       ev.Seq,
				StationId: ev.StationID,
				ItemName:  ev.ItemName,
				Status:    ev.Status,
				Detail:    ev.Detail,
				ChangedAt: custype.ToUnixMs(ev.ChangedAt),
			},
		}, nil)
	}
	if feedNotifier != nil && len(res.StatusEvents) > 0 {
		feedNotifier.Notify()
	}
	return true
}

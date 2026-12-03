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

func fullSyncConfigClient(conn net.Conn, upstream *upstreamSyncState) (retOk bool) {
	encoder := json.NewEncoder(conn)
	decoder := json.NewDecoder(conn)

	// update stations
	oldSs, err := db.GetStationsByUpstreamId(upstream.config.Id) // old stations
	if err != nil {
		slog.Error("Failed to get stations by upstream ID", "upstream_id", upstream.config.Id, "error", err)
		return
	}
	var newSs []db.StationFullInfo
	if err = decoder.Decode(&newSs); err != nil {
		slog.Error("Failed to decode stations full info", "error", err)
		return
	}
	newStations := make(map[uuid.UUID]db.StationFullInfo)
	for _, stationFull := range newSs {
		newStations[stationFull.Id] = stationFull
		oldDs, err := db.GetDevices(stationFull.Id) // old devices
		if err != nil {
			slog.Error("Failed to get devices", "station_id", stationFull.Id, "error", err)
			return
		}
		oldIs, err := db.GetItems(stationFull.Id) // old items
		if err != nil {
			slog.Error("Failed to get items", "station_id", stationFull.Id, "error", err)
			return
		}
		if n, err := db.SyncStation(upstream.config.Id, stationFull.Station); err != nil {
			slog.Error("Failed to sync station", "upstream_id", upstream.config.Id, "station_id", stationFull.Id, "error", err)
			return
		} else if n > 0 {
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncStation, Body: stationFull.Station}, nil)
		}
		// update station's cameras
		if n, err := db.SyncStationCannotEdit(stationFull.Station.Id, stationFull.Station.Cameras); err != nil {
			slog.Error("Failed to sync station cameras", "station_id", stationFull.Station.Id, "error", err)
			return
		} else if n > 0 {
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncStationCannotEdit, Body: stationFull.Station}, nil)
		}
		// update station's status
		if n, err := db.UpdateStationStatus(stationFull.Id, stationFull.Status, stationFull.StatusChangedAt.ToTime()); err != nil {
			slog.Error("Failed to update station status", "station_id", stationFull.Id, "error", err)
			return
		} else if n > 0 {
			body := common.StationStatusStruct{
				StationId:          stationFull.Id,
				Identifier:         stationFull.Identifier,
				StatusChangeStruct: common.StatusChangeStruct{Status: stationFull.Status, ChangedAt: stationFull.StatusChangedAt},
			}
			hub.Publish(BrokerStatus, SendMsgStruct{Type: kMsgUpdateStationStatus, Body: body}, nil)
			if stationFull.Status != "" && stationFull.StatusChangedAt > 0 {
				hub.Publish(BrokerStatusEvent, SendMsgStruct{
					Type: kMsgStatusEvent,
					Body: StatusEventBody{
						StationId:  stationFull.Id,
						Identifier: stationFull.Identifier,
						Status:     stationFull.Status,
						ChangedAt:  stationFull.StatusChangedAt,
					},
				}, nil)
			}
		}
		// update devices
		newDevices := make(map[string]struct{})
		for _, device := range stationFull.Devices {
			newDevices[device.StationId.String()+device.Name] = struct{}{}
			if n, err := db.SyncDevice(device); err != nil {
				slog.Error("Failed to sync device", "device_name", device.Name, "station_id", device.StationId, "error", err)
				return
			} else if n > 0 {
				hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncDevice, Body: device}, nil)
			} //If there is no update, there is no need to publish
		}
		for _, device := range oldDs {
			if _, ok := newDevices[device.StationId.String()+device.Name]; !ok {
				if n, err := db.DelDevice(device.StationId, device.Name); err != nil {
					slog.Error("Failed to delete device", "device_name", device.Name, "station_id", device.StationId, "error", err)
					return
				} else if n > 0 {
					hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelDevice, Body: device}, nil)
				} //If there is no update, there is no need to publish
			}
		}
		// update items
		newItems := make(map[common.StationItemStruct]struct{})
		for _, item := range stationFull.Items {
			newItems[common.StationItemStruct{StationId: item.StationId, ItemName: item.Name}] = struct{}{}
			if n, err := db.SyncItem(item); err != nil {
				slog.Error("Failed to sync item", "item_name", item.Name, "station_id", item.StationId, "error", err)
				return
			} else if n > 0 {
				hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgSyncItem, Body: item}, nil)
			} //If there is no update, there is no need to publish
		}
		for _, item := range oldIs {
			if _, ok := newItems[common.StationItemStruct{StationId: item.StationId, ItemName: item.Name}]; !ok {
				if n, err := db.DelItem(item.StationId, item.Name); err != nil {
					slog.Error("Failed to delete item", "item_name", item.Name, "station_id", item.StationId, "error", err)
					return
				} else if n > 0 {
					hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelItem, Body: item}, nil)
				} //If there is no update, there is no need to publish
			}
		}
	}
	for _, station := range oldSs {
		if _, ok := newStations[station.Id]; !ok {
			if n, err := db.DelUpstreamStation(upstream.config.Id, station.Id); err != nil {
				slog.Error("Failed to delete upstream station", "upstream_id", upstream.config.Id, "station_id", station.Id, "error", err)
				return
			} else if n > 0 {
				hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgDelUpstreamStation, Body: station.Id}, nil)
			} //If there is no update, there is no need to publish
		}
	}

	var newDrs []db.DeviceRecord
	if err = decoder.Decode(&newDrs); err != nil {
		slog.Error("Failed to decode device records", "error", err)
		return
	}
	for _, dr := range newDrs {
		if n, err := db.SyncDeviceRecord(dr); err != nil {
			slog.Error("Failed to sync device record", "device_record_id", dr.Id, "error", err)
			return
		} else if n > 0 {
			hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgEditDeviceRecord, Body: dr}, nil)
		} //If there is no update, there is no need to publish
	}

	var stationsLatestStatusLogRowId = make(map[uuid.UUID]int64)
	for _, station := range newSs {
		// get the latest status log rowId
		latestStatusLogRowId, err := db.GetLatestStatusLogRowId(station.Id)
		if err != nil {
			slog.Error("Failed to get latest status log row ID", "station_id", station.Id, "error", err)
			return
		}
		stationsLatestStatusLogRowId[station.Id] = latestStatusLogRowId
		slog.Debug("Retrieved latest status log", "identifier", station.Identifier, "row_id", latestStatusLogRowId)
	}

	if err = encoder.Encode(stationsLatestStatusLogRowId); err != nil {
		slog.Error("Failed to encode stations latest status log row ID", "error", err)
		return
	}

	var stationsMissStatusLogs = make(map[uuid.UUID][]common.RowIdItemStatusStruct)

	if err = decoder.Decode(&stationsMissStatusLogs); err != nil {
		slog.Error("Failed to decode stations miss status logs", "error", err)
		return
	}

	for stationId, missStatusLogs := range stationsMissStatusLogs {
		var latestLogByItem = make(map[string]int)
		for i, statusLog := range missStatusLogs {
			latestLogByItem[statusLog.ItemName] = i
		}
		for _, i := range latestLogByItem {
			statusLog := missStatusLogs[i]
			_, err = db.UpdateItemStatus(stationId, statusLog.ItemName, statusLog.Status, statusLog.ChangedAt.ToTime())
			if err != nil {
				slog.Error("Failed to update item status", "station_id", stationId, "item_name", statusLog.ItemName, "error", err)
				return
			}
		}
		for _, statusLog := range missStatusLogs {
			if n, err := db.SaveItemStatusLog(stationId, statusLog.RowId, statusLog.ItemName, statusLog.Status, statusLog.ChangedAt.ToTime()); err != nil {
				slog.Error("Failed to save item status log", "station_id", stationId, "item_name", statusLog.ItemName, "error", err)
				return
			} else if n > 0 {
				hub.Publish(BrokerConfig, SendMsgStruct{Type: kMsgMissItemStatus, Body: common.FullItemStatusStruct{
					StationId:             stationId,
					RowIdItemStatusStruct: statusLog,
				}}, nil)
				hub.Publish(BrokerStatusEvent, SendMsgStruct{
					Type: kMsgStatusEvent,
					Body: StatusEventBody{
						StationId: stationId,
						ItemName:  statusLog.ItemName,
						Status:    statusLog.Status,
						ChangedAt: statusLog.ChangedAt,
					},
				}, nil)
			}
		}
	}
	bumpConfigAndNotify()
	return true
}

func incrementSyncConfigClient(conn net.Conn, state *upstreamSyncState) {
	decoder := json.NewDecoder(conn)
	for {
		// msg 必须每轮新建：handleSyncConfigMsg 会把 msg.Body（json.RawMessage）按引用发布给
		// hub 的订阅者，由它们异步序列化。复用同一个变量时，Decode 会把下一条消息解码进
		// 同一块底层数组，尚未发出的上一条事件内容就被覆盖成下一条（或一段非法 JSON）。
		var msg RcvMsgStruct
		if err := decoder.Decode(&msg); err != nil {
			if err != io.EOF && !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "use of closed network connection") {
				slog.Error("Failed to decode increment sync config message", "error", err)
			}
			break
		}
		if !handleSyncConfigMsg(msg, state) {
			return
		}
	}
}

func handleSyncConfigMsg(msg RcvMsgStruct, upstream *upstreamSyncState) (retOk bool) {
	var (
		err error
		n   int64
	)
	editMu.Lock()
	defer editMu.Unlock()

	switch msg.Type {
	case kMsgSyncStation:
		var station db.Station
		if err = json.Unmarshal(msg.Body, &station); err != nil {
			slog.Error("Failed to unmarshal station data", "error", err)
			return
		}
		if n, err = db.SyncStation(upstream.config.Id, station); err != nil {
			slog.Error("Failed to sync station", "upstream_id", upstream.config.Id, "station_id", station.Id, "error", err)
			return
		}
	case kMsgSyncStationCannotEdit:
		var station db.Station
		if err = json.Unmarshal(msg.Body, &station); err != nil {
			slog.Error("Failed to unmarshal station cannot edit data", "error", err)
			return
		}
		if n, err = db.SyncStationCannotEdit(station.Id, station.Cameras); err != nil {
			slog.Error("Failed to sync station cameras", "station_id", station.Id, "error", err)
			return
		}
	case kMsgDelUpstreamStation:
		var stationId uuid.UUID
		if err = json.Unmarshal(msg.Body, &stationId); err != nil {
			slog.Error("Failed to unmarshal station ID for deletion", "error", err)
			return
		}
		if n, err = db.DelUpstreamStation(upstream.config.Id, stationId); err != nil {
			slog.Error("Failed to delete upstream station", "upstream_id", upstream.config.Id, "station_id", stationId, "error", err)
			return
		}
	case kMsgSyncDevice:
		var device db.Device
		if err = json.Unmarshal(msg.Body, &device); err != nil {
			slog.Error("Failed to unmarshal device data", "error", err)
			return
		}
		if n, err = db.SyncDevice(device); err != nil {
			slog.Error("Failed to sync device", "device_name", device.Name, "station_id", device.StationId, "error", err)
			return
		}
	case kMsgDelDevice:
		var device db.Device
		if err = json.Unmarshal(msg.Body, &device); err != nil {
			slog.Error("Failed to unmarshal device data for deletion", "error", err)
			return
		}
		if n, err = db.DelDevice(device.StationId, device.Name); err != nil {
			slog.Error("Failed to delete device", "device_name", device.Name, "station_id", device.StationId, "error", err)
			return
		}
	case kMsgSyncItem:
		var item db.Item
		if err = json.Unmarshal(msg.Body, &item); err != nil {
			slog.Error("Failed to unmarshal item data", "error", err)
			return
		}
		if n, err = db.SyncItem(item); err != nil {
			slog.Error("Failed to sync item", "item_name", item.Name, "station_id", item.StationId, "error", err)
			return
		}
	case kMsgDelItem:
		var item db.Item
		if err = json.Unmarshal(msg.Body, &item); err != nil {
			slog.Error("Failed to unmarshal item data for deletion", "error", err)
			return
		}
		if n, err = db.DelItem(item.StationId, item.Name); err != nil {
			slog.Error("Failed to delete item", "item_name", item.Name, "station_id", item.StationId, "error", err)
			return
		}
	case kMsgEditDeviceRecord:
		var dr db.DeviceRecord
		if err = json.Unmarshal(msg.Body, &dr); err != nil {
			slog.Error("Failed to unmarshal device record data", "error", err)
			return
		}
		if n, err = db.SyncDeviceRecord(dr); err != nil {
			slog.Error("Failed to sync device record", "device_record_id", dr.Id, "error", err)
			return
		}
	case kMsgUpdateStationStatus:
		var body common.StationStatusStruct
		if err = json.Unmarshal(msg.Body, &body); err != nil {
			slog.Error("Failed to unmarshal station status data", "error", err)
			return
		}
		if n, err = db.UpdateStationStatus(body.StationId, body.Status, body.ChangedAt.ToTime()); err != nil {
			slog.Error("Failed to update station status", "station_id", body.StationId, "status", body.Status, "error", err)
			return
		}
	case kMsgMissItemStatus, kMsgUpdateItemStatus:
		var body common.FullItemStatusStruct
		if err = json.Unmarshal(msg.Body, &body); err != nil {
			slog.Error("Failed to unmarshal item status data", "error", err)
			return
		}
		if n, err = db.UpdateAndSaveStatusLog(body.StationId, body.RowId, body.ItemName, body.Status, body.ChangedAt.ToTime()); err != nil {
			slog.Error("Failed to update and save item status log", "station_id", body.StationId, "item_name", body.ItemName, "error", err)
			return
		}
	// kMsgUpdateAvailable 的来源：
	// 1) 初次建立同步连接时的可用项快照：sync_server.handleSyncServerConn()
	// 2) 同步用户权限变更后：sync_hub.UpdatePermissions()
	// 3) 作为下游时从上游转发而来：handleSyncConfigMsg()
	// 4) 检测到新增 item 后：station_sync_func.SyncStationInfo() -> sync_hub.BroadcastAddItems() -> sync_hub.BroadcastAvailableChange()
	case kMsgUpdateAvailable:
		var body common.UUIDStringsMap
		if err = json.Unmarshal(msg.Body, &body); err != nil {
			slog.Error("Failed to unmarshal available items data", "error", err)
			return
		}
		n, err = db.UpdateAvailableItems(upstream.config.Id, body)
		if err != nil {
			slog.Error("Failed to update available items", "upstream_id", upstream.config.Id, "error", err)
			return
		}
		if n > 0 {
			hub.BroadcastAvailableChange(body)
			bumpConfigAndNotify()
			return true
		}
	}
	if n > 0 {
		// Convert RcvMsgStruct to SendMsgStruct so consumers can type-assert.
		// Body remains json.RawMessage, which json.Marshal passes through as-is.
		sendMsg := SendMsgStruct{Type: msg.Type, Body: msg.Body}
		switch msg.Type {
		case kMsgUpdateStationStatus, kMsgUpdateItemStatus:
			hub.Publish(BrokerStatus, sendMsg, nil)
			switch msg.Type {
			case kMsgUpdateStationStatus:
				var body common.StationStatusStruct
				if json.Unmarshal(msg.Body, &body) == nil {
					hub.Publish(BrokerStatusEvent, SendMsgStruct{
						Type: kMsgStatusEvent,
						Body: StatusEventBody{
							StationId:  body.StationId,
							Identifier: body.Identifier,
							Status:     body.Status,
							ChangedAt:  body.ChangedAt,
						},
					}, nil)
				}
			case kMsgUpdateItemStatus:
				var body common.FullItemStatusStruct
				if json.Unmarshal(msg.Body, &body) == nil {
					hub.Publish(BrokerStatusEvent, SendMsgStruct{
						Type: kMsgStatusEvent,
						Body: StatusEventBody{
							StationId:  body.StationId,
							Identifier: body.Identifier,
							ItemName:   body.ItemName,
							Status:     body.Status,
							ChangedAt:  body.ChangedAt,
						},
					}, nil)
				}
			}
			if feedNotifier != nil {
				feedNotifier.Notify()
			}
		default:
			hub.Publish(BrokerConfig, sendMsg, nil)
			bumpConfigAndNotify()
		}
	}
	return true
}

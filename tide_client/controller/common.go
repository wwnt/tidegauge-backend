package controller

import (
	"encoding/json"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"tide/common"
	"tide/pkg/custype"
	"tide/pkg/project"
	"tide/tide_client/db"
	"tide/tide_client/device"
	"tide/tide_client/global"
)

var (
	connRegMu sync.RWMutex
	connReg   = make(map[string]any)
)

func RegisterConn(name string, d any) {
	connRegMu.Lock()
	defer connRegMu.Unlock()
	if d == nil {
		panic("Register device is nil")
	}
	if _, dup := connReg[name]; dup {
		panic("Register called twice for device " + name)
	}
	connReg[name] = d
}

func GetRegConn(name string) any {
	connRegMu.RLock()
	defer connRegMu.RUnlock()
	return connReg[name]
}

func Init() {
	db.Init()
	project.RegisterReleaseFunc(db.Close)
	stationInfo.Identifier = global.Config.Identifier

	notify := make(chan struct{}, 1)

	itemNames := addDevices()
	if addRpiStatus() {
		itemNames = append(itemNames, rpiItemName)
	}
	if err := db.EnsureItems(itemNames, device.GPIOItems()); err != nil {
		slog.Error("Failed to ensure local items", "error", err)
		os.Exit(1)
	}

	// Start the consumer before initial cleanup because addDevices cron tasks already push into DataReceive.
	go receiveData(notify)

	scheduleRemoveOutdatedData()

	for name := range global.Config.Cameras.List {
		stationInfo.Cameras = append(stationInfo.Cameras, name)
	}
	// map 迭代顺序随机；排序保证每次重启发给服务端的 station info 一致。
	sort.Strings(stationInfo.Cameras)

	go runSyncLoop(notify)
	startGnssSync()
}

func addDevices() []string {
	var info = stationInfo.Devices
	for connType, files := range global.Config.Devices {
		connFunc, ok := GetRegConn(connType).(func(json.RawMessage) common.StringMapMap)
		if !ok {
			slog.Error("Unknown conn type in config", "conn_type", connType,
				"known_types", []string{"uart", "tcp", "i2c", "gpio"})
			os.Exit(1)
		}
		for _, filename := range files {
			rawConf, err := os.ReadFile(filename)
			if err != nil {
				slog.Error("Failed to read config file", "filename", filename, "error", err)
				os.Exit(1)
			}
			subInfo := connFunc(rawConf)
			device.MergeInfo(info, subInfo)
		}
	}

	var itemNames []string
	var seen = make(map[string]struct{})
	for deviceName, items := range info {
		for typ, name := range items {
			if _, ok := seen[name]; ok {
				slog.Error("Duplicate item name", "item_name", name, "device_name", deviceName, "type", typ)
				os.Exit(1)
			}
			if common.ContainsIllegalCharacter(name) {
				slog.Error("Illegal item name", "item_name", name, "allowed_chars", "[0-9A-Za-z_]")
				os.Exit(1)
			}
			seen[name] = struct{}{}
			itemNames = append(itemNames, name)
		}
	}
	return itemNames
}

func signalNotify(notify chan<- struct{}) {
	if notify == nil {
		return
	}
	select {
	case notify <- struct{}{}:
	default:
	}
}

func receiveData(notify chan<- struct{}) {
	for itemsData := range device.DataReceive {
		if len(itemsData) == 0 {
			continue
		}
		samples := make([]db.Sample, 0, len(itemsData))
		for _, d := range itemsData {
			at := d.At
			if at == 0 {
				at = custype.ToUnixMs(time.Now())
			}
			samples = append(samples, db.Sample{
				ItemName:   d.ItemName,
				RecordedAt: at.ToInt64(),
				Value:      d.Value,
				IsGPIO:     d.Typ == common.MsgGpioData,
				Detail:     d.Detail,
			})
		}
		changed, err := db.RecordRound(samples)
		if err != nil {
			slog.Error("Failed to record polling round", "error", err)
			continue
		}
		if changed {
			signalNotify(notify)
		}
	}
}

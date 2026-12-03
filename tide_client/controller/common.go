package controller

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"tide/internal/common"
	"tide/internal/custype"
	"tide/internal/lifecycle"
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

func Init(lc *lifecycle.Lifecycle) {
	if lc == nil {
		lc = lifecycle.New(context.Background())
	}
	db.Init()
	lc.OnCleanup("sqlite", func(context.Context) error {
		db.Close()
		return nil
	})
	stationInfo.Identifier = global.Config.Identifier

	notify := make(chan struct{}, 1)

	itemNames := addDevices(lc)
	if addRpiStatus() {
		itemNames = append(itemNames, rpiItemName)
	}
	if err := db.EnsureItems(itemNames, device.GPIOItems()); err != nil {
		slog.Error("Failed to ensure local items", "error", err)
		os.Exit(1)
	}

	lc.OnStop("cron", func(ctx context.Context) error {
		stopCtx := global.CronJob.Stop()
		select {
		case <-stopCtx.Done():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	// Start the consumer before initial cleanup because addDevices cron tasks already push into DataReceive.
	lc.Go("receive-data", func(ctx context.Context) {
		receiveData(ctx, notify)
	})

	scheduleRemoveOutdatedData()

	for name := range global.Config.Cameras.List {
		stationInfo.Cameras = append(stationInfo.Cameras, name)
	}
	// map 迭代顺序随机；排序保证每次重启发给服务端的 station info 一致。
	sort.Strings(stationInfo.Cameras)

	lc.Go("station-sync", func(ctx context.Context) {
		runSyncLoop(ctx, notify)
	})
	startGnssSync(lc)
}

func addDevices(lc *lifecycle.Lifecycle) []string {
	var info = stationInfo.Devices
	for connType, files := range global.Config.Devices {
		connFunc, ok := GetRegConn(connType).(func(*lifecycle.Lifecycle, json.RawMessage) common.StringMapMap)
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
			subInfo := connFunc(lc, rawConf)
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

func receiveData(ctx context.Context, notify chan<- struct{}) {
	record := func(itemsData []device.ItemData) {
		if len(itemsData) == 0 {
			return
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
			return
		}
		if changed {
			signalNotify(notify)
		}
	}

	for {
		select {
		case itemsData, ok := <-device.DataReceive:
			if !ok {
				return
			}
			record(itemsData)
		case <-ctx.Done():
			for {
				select {
				case itemsData, ok := <-device.DataReceive:
					if !ok {
						return
					}
					record(itemsData)
				default:
					return
				}
			}
		}
	}
}

package controller

import (
	"encoding/json"
	"log/slog"
	"os"
	"tide/internal/common"
	"tide/internal/lifecycle"
	"tide/tide_client/connwrap"
	"tide/tide_client/connwrap/uart"
	"tide/tide_client/device"
)

func init() {
	RegisterConn("uart", newUartConn)
}

type uartDeviceConfig struct {
	Port        string          `json:"port"`
	ReadTimeout uint32          `json:"read_timeout"`
	Mode        uart.Mode       `json:"mode"`
	Model       string          `json:"model"`
	Config      json.RawMessage `json:"config"`
}

func newUartConn(_ *lifecycle.Lifecycle, rawConf json.RawMessage) common.StringMapMap {
	var conf uartDeviceConfig
	common.Must(json.Unmarshal(rawConf, &conf))

	connCommon, err := uart.StartUart(conf.Port, conf.ReadTimeout, conf.Mode)
	if err != nil {
		slog.Error("Connecting", "port", conf.Port, "error", err)
		os.Exit(1)
	}

	bus := connwrap.NewBus(connCommon)
	slog.Info("Connection manager started", "port", conf.Port)

	subInfo := device.MustBusDevice(conf.Model).NewBusDevice(bus, conf.Config)
	var info = make(common.StringMapMap)
	device.MergeInfo(info, subInfo)
	return info
}

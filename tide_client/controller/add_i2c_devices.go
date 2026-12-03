package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"tide/internal/common"
	"tide/internal/lifecycle"
	"tide/tide_client/device"

	"periph.io/x/host/v3/sysfs"
)

func init() {
	RegisterConn("i2c", newI2cConn)
}

type i2cDeviceConfig struct {
	BusNumber int `json:"bus_number"`
	Config    []struct {
		Model  string          `json:"model"`
		Config json.RawMessage `json:"config"`
	} `json:"config"`
}

func newI2cConn(lc *lifecycle.Lifecycle, rawConf json.RawMessage) common.StringMapMap {
	var conf i2cDeviceConfig
	common.Must(json.Unmarshal(rawConf, &conf))

	bus, err := sysfs.NewI2C(conf.BusNumber)
	if err != nil {
		slog.Error("Connecting", "i2c", conf.BusNumber, "error", err)
		os.Exit(1)
	}
	if lc != nil {
		lc.OnCleanup(fmt.Sprintf("i2c-%d", conf.BusNumber), func(context.Context) error {
			return bus.Close()
		})
	}
	slog.Info("Connected", "i2c", conf.BusNumber)

	var info = make(common.StringMapMap)
	for _, deviceConf := range conf.Config {
		subInfo := device.MustI2CDevice(deviceConf.Model).NewI2CDevice(bus, deviceConf.Config)
		device.MergeInfo(info, subInfo)
	}
	return info
}

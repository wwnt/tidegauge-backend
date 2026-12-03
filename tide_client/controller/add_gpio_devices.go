//go:build linux

package controller

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"tide/internal/common"
	"tide/internal/lifecycle"
	"tide/tide_client/device"

	"github.com/warthog618/go-gpiocdev"
)

func init() {
	RegisterConn("gpio", newGpioConn)
}

type gpioDevicesConfig struct {
	Name   string `json:"name"`
	Config []struct {
		Model  string          `json:"model"`
		Config json.RawMessage `json:"config"`
	} `json:"config"`
}

func newGpioConn(lc *lifecycle.Lifecycle, rawConf json.RawMessage) common.StringMapMap {
	var conf gpioDevicesConfig
	common.Must(json.Unmarshal(rawConf, &conf))

	rpiGPIO, err := gpiocdev.NewChip(conf.Name)
	if err != nil {
		slog.Error("Connecting", "gpio", conf.Name, "error", err)
		os.Exit(1)
	}
	if lc != nil {
		lc.OnCleanup("gpio-chip:"+conf.Name, func(context.Context) error {
			return rpiGPIO.Close()
		})
	}
	slog.Info("Connected", "gpio", conf.Name)

	var info = make(common.StringMapMap)
	for _, deviceConf := range conf.Config {
		subInfo := device.MustGPIODevice(deviceConf.Model).NewGPIODevice(lc, rpiGPIO, deviceConf.Config)
		device.MergeInfo(info, subInfo)
	}
	return info
}

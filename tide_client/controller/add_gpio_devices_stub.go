//go:build !linux

package controller

import (
	"encoding/json"
	"log/slog"
	"os"
	"tide/internal/common"
	"tide/internal/lifecycle"
)

func init() {
	RegisterConn("gpio", newGpioConn)
}

func newGpioConn(_ *lifecycle.Lifecycle, _ json.RawMessage) common.StringMapMap {
	slog.Error("GPIO connections are only supported on linux")
	os.Exit(1)
	return nil
}

//go:build !linux

package device

import (
	"encoding/json"
	"log/slog"
	"os"
	"tide/internal/common"
	"tide/internal/lifecycle"
)

func init() {
	RegisterDevice("GPIOStateDetection", unsupportedGPIODevice("GPIOStateDetection"))
	RegisterDevice("RG13", unsupportedGPIODevice("RG13"))
}

type unsupportedGPIODevice string

func (d unsupportedGPIODevice) NewGPIODevice(_ *lifecycle.Lifecycle, _ any, _ json.RawMessage) common.StringMapMap {
	slog.Error("GPIO device model is only supported on linux", "model", string(d))
	os.Exit(1)
	return nil
}

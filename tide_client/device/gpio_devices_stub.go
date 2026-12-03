//go:build !linux

package device

import (
	"encoding/json"
	"log/slog"
	"os"
	"tide/common"
	"tide/pkg/project"
)

func init() {
	RegisterDevice("GPIOStateDetection", unsupportedGPIODevice("GPIOStateDetection"))
	RegisterDevice("RG13", unsupportedGPIODevice("RG13"))
}

type unsupportedGPIODevice string

func (d unsupportedGPIODevice) NewGPIODevice(_ *project.Lifecycle, _ any, _ json.RawMessage) common.StringMapMap {
	slog.Error("GPIO device model is only supported on linux", "model", string(d))
	os.Exit(1)
	return nil
}

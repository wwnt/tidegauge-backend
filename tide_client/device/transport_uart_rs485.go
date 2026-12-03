package device

import (
	"encoding/json"
	"tide/internal/common"
	"tide/tide_client/connwrap"
)

func init() {
	RegisterDevice("uart-rs485", &uartRs485{})
}

type uartRs485 struct{}

func (uartRs485) NewBusDevice(bus *connwrap.Bus, rawConf json.RawMessage) common.StringMapMap {
	var conf []struct {
		Model  string          `json:"model"`
		Config json.RawMessage `json:"config"`
	}
	common.Must(json.Unmarshal(rawConf, &conf))
	var info = make(common.StringMapMap)
	for _, subDevice := range conf {
		subInfo := MustBusDevice(subDevice.Model).NewBusDevice(bus, subDevice.Config)
		MergeInfo(info, subInfo)
	}
	return info
}

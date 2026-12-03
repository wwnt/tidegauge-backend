package device

import (
	"encoding/json"
	"tide/internal/common"
	"tide/tide_client/connwrap"
)

func init() {
	RegisterDevice("uart-rs232", &uartRs232{})
}

type uartRs232 struct{}

func (uartRs232) NewBusDevice(bus *connwrap.Bus, rawConf json.RawMessage) common.StringMapMap {
	var conf struct {
		Model  string          `json:"model"`
		Config json.RawMessage `json:"config"`
	}
	common.Must(json.Unmarshal(rawConf, &conf))
	var info = make(common.StringMapMap)

	subInfo := MustBusDevice(conf.Model).NewBusDevice(bus, conf.Config)
	MergeInfo(info, subInfo)

	return info
}

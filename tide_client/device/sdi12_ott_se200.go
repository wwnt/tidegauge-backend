package device

import (
	"encoding/json"
	"log/slog"
	"tide/internal/common"
	"tide/tide_client/connwrap"
	"tide/tide_client/protocol/sdi12"
	"time"
)

func init() {
	RegisterDevice("SE200", &se200{
		minLevel: -30.0,
		maxLevel: 30.0,
	})
}

type se200 struct {
	minLevel float64
	maxLevel float64
}

var (
	_ BusDevice   = (*se200)(nil)
	_ SDI12Device = (*se200)(nil)
)

func (d *se200) NewBusDevice(bus *connwrap.Bus, rawConf json.RawMessage) common.StringMapMap {
	return d.NewSDI12Device(sdi12.NewSession(bus, sdi12.ModeNative), rawConf)
}

func (d *se200) readOnce(session *sdi12.Session, addr string, extraWakeTime byte, correction float64, wait time.Duration) *float64 {
	// OTT SE 200 implements SDI-12 v1.2 (no CRC-16 commands) and emits a
	// trailing "a\r\n" service request after "a00101\r\n" even on aC!.
	// VerifyByReRead compensates for the lack of hardware CRC by requiring two
	// matching aD0! reads (with a 3rd-read tie-breaker on mismatch).
	values, err := session.Measure(
		sdi12.MeasureOptions{
			Addr:                 addr,
			ExtraWakeTime:        extraWakeTime,
			UseCRC:               false,
			ExpectedAck:          addr + "00101",
			ExpectServiceRequest: true,
			Wait:                 wait,
		},
		sdi12.DataOptions{
			Addr:            addr,
			ExtraWakeTime:   extraWakeTime,
			ResultsExpected: 1,
			UseCRC:          false,
			VerifyByReRead:  true,
		},
	)
	if err != nil {
		slog.Error("Failed to read SDI-12 device", "device", "SE200", "addr", addr, "error", err)
		return nil
	}
	if values[0] != nil {
		val := *values[0] + correction
		// 闭区间：恰好等于上下限的读数保留（原先用严格不等号，会丢掉边界值）。
		if d.minLevel <= val && val <= d.maxLevel {
			return &val
		}
		return nil
	}
	return nil
}

func (d *se200) NewSDI12Device(session *sdi12.Session, rawConf json.RawMessage) map[string]map[string]string {
	var conf struct {
		DeviceName    string  `json:"device_name"`
		Addr          string  `json:"addr"`
		ExtraWakeTime byte    `json:"extra_wake_time"`
		Cron          string  `json:"cron"`
		ItemName      string  `json:"item_name"`
		Correction    float64 `json:"correction"`
	}
	common.Must(json.Unmarshal(rawConf, &conf))

	var job = func() *float64 {
		return d.readOnce(session, conf.Addr, conf.ExtraWakeTime, conf.Correction, time.Second)
	}
	AddCronJobWithOneItem(conf.Cron, conf.ItemName, job)
	return map[string]map[string]string{conf.DeviceName: {"water_distance": conf.ItemName}}
}

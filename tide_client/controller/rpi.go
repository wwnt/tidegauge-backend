package controller

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"time"

	"tide/internal/common"
	"tide/internal/custype"
	"tide/tide_client/device"
	"tide/tide_client/global"
)

const (
	rpiDeviceName = "system"
	rpiItemType   = "cpu_temp"
	rpiItemName   = "rpi_cpu_temp"
)

// addRpiStatus probes vcgencmd and, if available on Raspberry Pi, registers rpi_cpu_temp
// as an ordinary item fed through device.DataReceive.
func addRpiStatus() (enabled bool) {
	if _, err := rpiCPUTemp(); err != nil {
		// 非树莓派或未安装 vcgencmd：不上报 CPU 温度，但要留一条日志说明原因。
		slog.Info("Raspberry Pi status reporting disabled: vcgencmd probe failed", "error", err)
		return false
	}

	if stationInfo.Devices[rpiDeviceName] == nil {
		stationInfo.Devices[rpiDeviceName] = make(map[string]string)
	}
	stationInfo.Devices[rpiDeviceName][rpiItemType] = rpiItemName

	_, err := global.CronJob.AddFunc("@every 60s", func() {
		at := custype.ToUnixMs(time.Now())
		temp, rErr := rpiCPUTemp()
		sample := device.ItemData{
			At:       at,
			Typ:      common.MsgData,
			ItemName: rpiItemName,
		}
		if rErr != nil {
			slog.Error("Failed to get raspberry pi status", "error", rErr)
			sample.Detail = rErr.Error()
		} else {
			sample.Value = &temp
		}
		device.DataReceive <- []device.ItemData{sample}
	})
	if err != nil {
		slog.Error("Failed to add raspberry pi status cron job", "error", err)
		os.Exit(1)
	}
	return true
}

func rpiCPUTemp() (float64, error) {
	b, err := exec.Command("vcgencmd", "measure_temp").Output()
	if err != nil {
		return 0, err
	}
	var temp float64
	//temp=45.7'C\n
	if _, err = fmt.Sscanf(string(b), "temp=%f'C\n", &temp); err != nil {
		return 0, err
	}
	return temp, nil
}

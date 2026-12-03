package global

import (
	"encoding/json"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/lmittmann/tint"
	"github.com/robfig/cron/v3"
)

type Ftp struct {
	Path string `json:"path"`
	// HoldDays 是保留天数（JSON 里写整数天数，如 3）。使用处换算为
	// time.Duration(HoldDays) * 24 * time.Hour。
	HoldDays int `json:"hold_days"`
}

type GnssReceiver struct {
	URL               string `json:"url"`
	Username          string `json:"username"`
	Password          string `json:"password"`
	Session           string `json:"session"`
	RinexVersion      string `json:"rinex_version"`
	UploadRinex       *bool  `json:"upload_rinex"`
	UploadURL         string `json:"upload_url"`
	StationIdentifier string `json:"station_identifier"`
	UploadToken       string `json:"upload_token"`
	PollIntervalSec   int    `json:"poll_interval_sec"`
	LookbackDays      int    `json:"lookback_days"`
}

var Config struct {
	LogLevel   string              `json:"log_level"`
	Listen     string              `json:"listen"`
	Server     string              `json:"server"`
	Identifier string              `json:"identifier"`
	Token      string              `json:"token"`
	Devices    map[string][]string `json:"devices"`
	Db         struct {
		Dsn      string `json:"dsn"`
		HoldDays int    `json:"hold_days"` // 保留天数；换算方式同 Ftp.HoldDays
	} `json:"db"`
	Gnss struct {
		Ftp      Ftp          `json:"ftp"`
		Receiver GnssReceiver `json:"receiver"`
	} `json:"gnss"`
	Cameras struct {
		Ftp  Ftp `json:"ftp"`
		List map[string]struct {
			Snapshot string `json:"snapshot"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"list"`
	} `json:"cameras"`
}

var CronJob *cron.Cron

func Init(name string) {
	b, err := os.ReadFile(name)
	if err != nil {
		log.Fatal(err)
	}
	if err = json.Unmarshal(b, &Config); err != nil {
		log.Fatal(err)
	}

	initLogger()

	CronJob = cron.New(
		cron.WithParser(cron.NewParser(cron.SecondOptional|cron.Minute|cron.Hour|cron.Dom|cron.Month|cron.Dow|cron.Descriptor)),
		cron.WithChain(cron.Recover(cron.DefaultLogger)))
	CronJob.Start()
}

func initLogger() {
	var level slog.Level
	switch Config.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	handler := tint.NewHandler(os.Stdout, &tint.Options{
		Level:      level,
		TimeFormat: time.DateTime,
		AddSource:  true,
	})
	slog.SetDefault(slog.New(handler))
}

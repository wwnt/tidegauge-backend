package controller

import (
	"context"
	"log"
	"os"
	"testing"
	"time"

	"tide/internal/common"
	"tide/internal/lifecycle"
	"tide/tide_client/db"
	"tide/tide_client/global"
)

var notifyCh chan struct{}

func TestMain(m *testing.M) {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	global.Init("../config.test.json")
	db.Init()
	db.InitDB()

	lc := lifecycle.New(context.Background())
	notifyCh = make(chan struct{}, 1)
	lc.Go("receive-data", func(ctx context.Context) {
		receiveData(ctx, notifyCh)
	})

	rc := m.Run()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = lc.Shutdown(shutdownCtx)
	db.Close()
	os.Exit(rc)
}

var station1Info = common.StationInfoStruct{
	Identifier: "station1",
	Devices: common.StringMapMap{
		"地点1温湿度": {
			"air_humidity": "item1",
		},
		"地点1能见度": {
			"air_visibility": "item2",
		},
	},
	Cameras: []string{"camera1"},
}

package controller

import (
	"log"
	"os"
	"testing"

	"tide/common"
	"tide/tide_client/db"
	"tide/tide_client/global"
)

var notifyCh chan struct{}

func TestMain(m *testing.M) {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	global.Init("../config.test.json")
	db.Init()
	db.InitDB()

	notifyCh = make(chan struct{}, 1)
	go receiveData(notifyCh)

	rc := m.Run()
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

package controller

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"tide/internal/common"
	"tide/internal/lifecycle"
	"tide/tide_server/auth"
	"tide/tide_server/db"
	"tide/tide_server/global"
	"tide/tide_server/test"
)

func TestMain(m *testing.M) {
	if os.Getenv("TIDE_RUN_INTEGRATION_TESTS") == "" {
		// This package's tests require a real Postgres and the ability to bind/listen on a local port.
		// Keep them opt-in so `go test ./...` remains unit-test-only by default.
		os.Exit(0)
	}

	log.SetFlags(log.LstdFlags | log.Lshortfile)

	global.ReadConfig("../config.test.json")
	// 测试会走 /auth/register、/users/applications/approve 等会发通知邮件的接口；
	// 无论 config.test.json 里配了什么 SMTP 账号，测试都不能真的发信。
	global.Smtp.Auth = nil
	global.Config.Debug = true
	global.Config.Keycloak.BasePath = ""
	if global.Config.Jwt.Expire <= 0 {
		global.Config.Jwt.Expire = 3600
	}

	// slog is already initialized in global.ReadConfig
	slog.Info("Test environment initialized")

	cleanupDB, err := test.InitDB()
	if err != nil {
		log.Fatal(err)
	}
	// 测试不得访问外网（IOC/PSMSL）；禁用后台外网定时刷新。
	disableExternalSeaRefresh = true
	lc := lifecycle.New(context.Background())
	Init(lc)
	err = userManager.AddUser(auth.User{
		UserBaseInfo: auth.UserBaseInfo{
			Username: test.AdminUsername,
			Password: test.AdminPassword,
		},
		UserAuthority: auth.UserAuthority{
			Role: auth.SuperAdmin,
		},
	})
	if err != nil && !errors.Is(err, auth.ErrUserDuplicate) {
		log.Fatal(err)
	}
	router = setupRouter()
	testServer = httptest.NewServer(router)

	exitCode := m.Run()

	testServer.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := lc.Shutdown(shutdownCtx); err != nil {
		log.Printf("test lifecycle shutdown error: %v", err)
	}
	cleanupDB()
	os.Exit(exitCode)
}

var (
	router     http.Handler
	testServer *httptest.Server

	station1 = db.Station{
		Id:              uuid.New(),
		Identifier:      "station1",
		Name:            "站1",
		IpAddr:          "",
		Location:        nil,
		Partner:         nil,
		Cameras:         nil,
		Status:          "",
		StatusChangedAt: 0,
		Upstream:        false,
	}
	station1Info = common.StationInfoStruct{
		Identifier: "station1",
		Devices: common.StringMapMap{
			"地点1温湿度": {
				"air_humidity": "location1_air_humidity",
			},
			"地点1能见度": {
				"air_visibility": "location1_air_visibility",
			},
		},
		Cameras: []string{"camera1"},
	}
	stationsFullInfo = []db.StationFullInfo{
		{
			Station: station1,
			Items: []db.Item{

				{StationId: station1.Id, Name: "location1_air_humidity", Type: "air_humidity", DeviceName: "地点1温湿度", Status: common.Abnormal, StatusChangedAt: 1000, Available: true},
				{StationId: station1.Id, Name: "location1_air_visibility", Type: "air_visibility", DeviceName: "地点1能见度", Status: common.Normal, StatusChangedAt: 2000, Available: true},
			},
			Devices: []db.Device{
				{StationId: station1.Id, Name: "地点1温湿度", Specs: test.JsonNull, LastMaintenance: 2000},
				{StationId: station1.Id, Name: "地点1能见度", Specs: test.JsonNull, LastMaintenance: 2000},
			},
		},
	}

	deviceRecords = []db.DeviceRecord{
		{Id: uuid.New(), StationId: station1.Id, DeviceName: "地点1温湿度", Record: "1", CreatedAt: 1000, UpdatedAt: 1200, Version: 2},
		{Id: uuid.New(), StationId: station1.Id, DeviceName: "地点1能见度", Record: "2", CreatedAt: 1000, UpdatedAt: 1200, Version: 2},
	}

	user01 = auth.User{
		UserBaseInfo: auth.UserBaseInfo{Username: "user01", Password: test.AdminPassword, Email: ""},
	}
	permissions = common.UUIDStringsMap{
		station1.Id: {"location1_air_humidity", "location1_air_visibility"},
	}
)

func truncateDB(t *testing.T) {
	var err error

	_, err = db.TideDB.Exec(`
truncate table item_data restart identity cascade;
truncate table status_events restart identity cascade;
truncate table sync_state restart identity cascade;
truncate table devices restart identity cascade;
truncate table device_record restart identity cascade;
truncate table upstreams restart identity cascade;
truncate table upstream_stations restart identity cascade;
truncate table permissions_item_data restart identity cascade;
truncate table items restart identity cascade;
truncate table stations restart identity cascade;
truncate table permissions_camera_status restart identity cascade;
`)
	require.NoError(t, err)
	_, err = db.EnsureSyncState()
	require.NoError(t, err)
}

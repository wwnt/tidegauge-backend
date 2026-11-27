package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"tide/pkg/project"
	"tide/tide_server/controller"
	"tide/tide_server/db"
	"tide/tide_server/global"
	"tide/tide_server/test"
)

func init() {
	log.SetFlags(log.LstdFlags | log.Llongfile)
}

func main() {
	initKeycloak := flag.Bool("initKeycloak", false, "initialize keycloak")
	migrate := flag.Bool("migrate", false, "upgrade Postgres schema and migrate legacy tables, then exit")
	migrateVerifyOnly := flag.Bool("migrate-verify-only", false, "verify legacy migration counts without writing, then exit")
	wkDir := flag.String("dir", ".", "working dir")
	flag.BoolVar(&global.Config.Debug, "debug", true, "debug mode")
	cfgName := flag.String("config", "config.json", "Config file")
	flag.Parse()

	if err := os.Chdir(*wkDir); err != nil {
		log.Fatal(err)
	}

	global.ReadConfig(*cfgName)

	if *initKeycloak {
		scanner := bufio.NewScanner(os.Stdin)
		fmt.Print("Enter password for Superadmin (The first user on install will be the superadmin. A superadmin can adjust other users' privileges, including making them admin.): ")
		var adminPassword string
		if scanner.Scan() {
			adminPassword = scanner.Text()
		}

		if err := scanner.Err(); err != nil {
			log.Fatal(err)
		}
		test.InitKeycloak(test.AdminUsername, adminPassword, false)
		return
	}

	if *migrate || *migrateVerifyOnly {
		if err := db.OpenForMigration(); err != nil {
			log.Fatalf("Failed to open database: %v", err)
		}
		defer db.CloseDB()
		report, err := db.MigrateLegacyData(*migrateVerifyOnly)
		if err != nil {
			log.Fatalf("Migration failed: %v", err)
		}
		out, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(out))
		return
	}

	controller.Init()

	project.Run(startRunningStatus, stopRunningStatus, abortedRunningStatus)
	project.CallReleaseFunc()
}

func startRunningStatus() {
	slog.Info("update running status", "status", "started")
}
func stopRunningStatus() {
	slog.Info("update running status", "status", "stopped")
}
func abortedRunningStatus(t time.Time) {
	slog.Info("update running status", "status", "aborted", "at", t)
}

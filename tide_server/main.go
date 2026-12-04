package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tide/internal/lifecycle"
	"tide/tide_server/controller"
	"tide/tide_server/db"
	"tide/tide_server/global"
)

func init() {
	log.SetFlags(log.LstdFlags | log.Llongfile)
}

func main() {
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

	lc := lifecycle.New(context.Background())
	if err := lifecycle.StartHeartbeat(lc, "lastActive", 30*time.Second, func(t time.Time) {
		slog.Info("update running status", "status", "aborted", "at", t)
	}); err != nil {
		log.Fatal(err)
	}

	controller.Init(lc)
	slog.Info("update running status", "status", "started")

	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	<-sigCtx.Done()
	stopSig()

	slog.Info("update running status", "status", "stopping")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := lc.Shutdown(shutdownCtx); err != nil {
		slog.Error("Graceful shutdown finished with errors", "error", err)
	}
	slog.Info("update running status", "status", "stopped")
}

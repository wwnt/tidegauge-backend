package db

import (
	"database/sql"
	"log/slog"
	"os"
	"time"

	"tide/internal/common"
	"tide/tide_server/global"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
)

var (
	TideDB *sql.DB
	seaDB  *sql.DB
)

func openDB() error {
	var err error
	TideDB, err = sql.Open("pgx", global.Config.Db.Tide.DSN(""))
	if err != nil {
		return err
	}
	TideDB.SetMaxOpenConns(25)
	TideDB.SetMaxIdleConns(10)
	TideDB.SetConnMaxLifetime(30 * time.Minute)

	seaDB, err = sql.Open("pgx", global.Config.Db.Sea.DSN(""))
	if err != nil {
		return err
	}
	seaDB.SetMaxOpenConns(10)
	seaDB.SetMaxIdleConns(4)
	seaDB.SetConnMaxLifetime(30 * time.Minute)
	return nil
}

// OpenForMigration opens database connections without running startup queries against new tables
// that may not yet exist before MigrateLegacyData runs.
func OpenForMigration() error {
	return openDB()
}

func Init() {
	if err := openDB(); err != nil {
		slog.Error("Failed to initialize database", "error", err)
		os.Exit(1)
	}
	if _, err := EnsureSyncState(); err != nil {
		slog.Error("Failed to ensure sync_state", "error", err)
		os.Exit(1)
	}
	if err := setAllDisconnected(); err != nil {
		slog.Error("Failed to set all stations disconnected", "error", err)
		os.Exit(1)
	}
	if err := setAllNotAvailable(); err != nil {
		slog.Error("Failed to set all upstream items not available", "error", err)
		os.Exit(1)
	}
}

func CloseDB() {
	_ = TideDB.Close()
	_ = seaDB.Close()
}

func checkResult(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func setAllDisconnected() error {
	now := time.Now().Truncate(time.Millisecond)
	ids, err := queryAll(TideDB, func(rows *sql.Rows, id *uuid.UUID) error {
		return rows.Scan(id)
	}, `select id from stations where upstream = false and deleted_at is null and status != $1`, common.Disconnected)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	events := make([]IngestStatusEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, IngestStatusEvent{
			StationID: id,
			ItemName:  "",
			ChangedAt: now,
			Status:    common.Disconnected,
			Detail:    "server_restart",
		})
	}
	_, err = Ingest(nil, events, nil, nil)
	return err
}

func setAllNotAvailable() error {
	_, err := TideDB.Exec(`update items set available='' where station_id in (select id from stations where upstream=true)`)
	return err
}

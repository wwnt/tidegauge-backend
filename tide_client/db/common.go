package db

import (
	"database/sql"
	"log/slog"
	"os"
	"strings"

	"tide/tide_client/global"

	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3"
)

var db *sql.DB

const schemaSQL = `
create table if not exists items (
    id                integer primary key,
    name              text    not null unique,
    status            text    not null default '',
    status_changed_at integer not null default 0
);

create table if not exists item_data (
    seq         integer primary key,
    item_id     integer not null references items (id),
    recorded_at integer not null,
    value       real    not null
);
create index if not exists item_data_recorded_at_idx on item_data (recorded_at);

create table if not exists status_events (
    seq        integer primary key,
    item_id    integer not null references items (id),
    changed_at integer not null,
    status     text    not null,
    detail     text    not null default ''
);
create index if not exists status_events_changed_at_idx on status_events (changed_at);

create table if not exists sync_state (
    id               integer primary key check (id = 1),
    client_log_id    text    not null,
    server_log_id    text    not null default '',
    acked_data_seq   integer not null default 0,
    acked_status_seq integer not null default 0
);`

func withSQLiteBusyTimeout(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" || trimmed == ":memory:" || strings.Contains(trimmed, "_busy_timeout=") {
		return dsn
	}
	if strings.Contains(trimmed, "?") {
		return trimmed + "&_busy_timeout=5000"
	}
	return trimmed + "?_busy_timeout=5000"
}

func Init() {
	var err error
	db, err = sql.Open("sqlite3", withSQLiteBusyTimeout(global.Config.Db.Dsn))
	if err != nil {
		slog.Error("Failed to open SQLite database", "dsn", global.Config.Db.Dsn, "error", err)
		os.Exit(1)
	}
	// Serialize in-process SQLite access to prevent SQLITE_BUSY between polling, ack saves, and daily cleanup.
	db.SetMaxOpenConns(1)
	if err = EnsureSchema(); err != nil {
		slog.Error("Failed to initialize SQLite schema", "error", err)
		os.Exit(1)
	}
}

func Close() {
	if db != nil {
		_ = db.Close()
	}
}

// InitDB is kept as a test-friendly schema initializer alias for EnsureSchema.
func InitDB() {
	if err := EnsureSchema(); err != nil {
		slog.Error("Failed to initialize SQLite schema", "error", err)
		os.Exit(1)
	}
}

// EnsureSchema idempotently creates the 4 station tables and ensures the singleton sync_state row.
func EnsureSchema() error {
	if _, err := db.Exec(`pragma busy_timeout = 5000`); err != nil {
		return err
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		return err
	}
	_, err := db.Exec(`insert or ignore into sync_state(id, client_log_id) values (1, ?)`, uuid.NewString())
	return err
}

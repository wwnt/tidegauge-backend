package db

import (
	"database/sql"
	"testing"
	"time"

	"tide/internal/common"
	"tide/tide_server/global"
	"tide/tide_server/test"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMigrateLegacyData(t *testing.T) {
	if testing.Short() {
		return
	}
	// This test runs only inside the integration suite (TestMain initializes global/TideDB when enabled).
	if TideDB == nil {
		return
	}

	// Build a temporary database initialized with the old pre-refactor schema.
	adminDB, err := sql.Open("pgx", global.Config.Db.Tide.DSN("postgres"))
	require.NoError(t, err)
	defer func() { _ = adminDB.Close() }()

	tmpDBName := "mig_" + uuid.NewString()[:8]
	_, err = adminDB.Exec(`create database "` + tmpDBName + `"`)
	require.NoError(t, err)
	defer func() {
		_, _ = adminDB.Exec(`select pg_terminate_backend(pid) from pg_stat_activity where datname=$1 and pid<>pg_backend_pid()`, tmpDBName)
		_, _ = adminDB.Exec(`drop database if exists "` + tmpDBName + `"`)
	}()

	legacyDB, err := sql.Open("pgx", global.Config.Db.Tide.DSN(tmpDBName))
	require.NoError(t, err)
	defer func() { _ = legacyDB.Close() }()

	_, err = legacyDB.Exec(`
		CREATE EXTENSION if not exists citext;
		CREATE EXTENSION if not exists hstore;
		create table stations (
			id uuid not null primary key,
			identifier varchar not null,
			name varchar not null,
			ip_addr varchar default '' not null,
			location jsonb default 'null' not null,
			partner jsonb default 'null' not null,
			status varchar default 'Disconnected' not null,
			status_changed_at timestamptz default 'epoch' not null,
			cameras jsonb default 'null' not null,
			upstream boolean default false not null,
			deleted_at timestamptz
		);
		create table devices (
			station_id uuid not null references stations on delete cascade,
			name varchar not null,
			specs jsonb default 'null' not null,
			last_maintenance timestamptz default 'epoch' not null,
			primary key (station_id, name)
		);
		create table items (
			station_id uuid not null,
			name varchar not null,
			type varchar default '' not null,
			device_name varchar default '' not null,
			status varchar default '' not null,
			status_changed_at timestamptz default 'epoch' not null,
			available hstore default '' not null,
			primary key (station_id, name),
			foreign key (station_id, device_name) references devices (station_id, name) on delete cascade
		);
		create table device_record (
			id uuid not null primary key,
			station_id uuid not null references stations on delete cascade,
			device_name varchar not null,
			record text not null,
			created_at timestamptz default now() not null,
			updated_at timestamptz default now() not null,
			upstream_version integer default 1 not null,
			version integer default 1 not null
		);
		create table upstreams (
			id serial not null primary key,
			username varchar not null,
			password varchar not null,
			url varchar not null,
			unique (username, url)
		);
		create table upstream_stations (
			upstream_id integer not null references upstreams on delete cascade,
			station_id uuid not null references stations on delete cascade,
			primary key (upstream_id, station_id)
		);
		create table users (
			username varchar not null primary key,
			password_hash text default '' not null,
			role smallint default 0 not null,
			email citext default '' not null,
			live_camera boolean default false not null
		);
		create table permissions_item_data (
			username varchar not null references users on delete cascade,
			station_id uuid not null,
			item_name varchar not null,
			primary key (username, station_id, item_name)
		);
		create table permissions_camera_status (
			username varchar not null references users on delete cascade,
			station_id uuid not null,
			camera_name varchar not null,
			primary key (username, station_id, camera_name)
		);
		create table item_status_log (
			station_id uuid not null references stations on delete cascade,
			row_id bigint not null,
			item_name varchar not null,
			status varchar not null,
			changed_at timestamptz not null,
			primary key (station_id, row_id)
		);
		create table rpi_status_log (
			station_id uuid not null references stations on delete cascade,
			cpu_temp double precision not null,
			timestamp timestamptz not null
		);
		create table water_level (
			station_id uuid not null,
			value double precision not null,
			timestamp timestamptz not null
		);
		create table retired_sensor (
			station_id uuid not null,
			value double precision not null,
			timestamp timestamptz not null
		);
	`)
	require.NoError(t, err)
	_ = test.JsonNull

	stID := uuid.New()
	_, err = legacyDB.Exec(`insert into stations(id, identifier, name) values ($1, 'st1', 'Station 1')`, stID)
	require.NoError(t, err)
	_, err = legacyDB.Exec(`insert into devices(station_id, name) values ($1, 'dev1')`, stID)
	require.NoError(t, err)
	_, err = legacyDB.Exec(`insert into items(station_id, name, type, device_name, available) values ($1, 'water_level', 'water_level', 'dev1', hstore('0', NULL))`, stID)
	require.NoError(t, err)

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	_, err = legacyDB.Exec(`insert into water_level(station_id, value, timestamp) values ($1, 1.5, $2), ($1, 1.6, $3)`, stID, t1, t2)
	require.NoError(t, err)
	_, err = legacyDB.Exec(`insert into retired_sensor(station_id, value, timestamp) values ($1, 42.0, $2)`, stID, t1)
	require.NoError(t, err)
	_, err = legacyDB.Exec(`insert into item_status_log(station_id, row_id, item_name, status, changed_at) values ($1, 1, 'water_level', $2, $3), ($1, 2, 'water_level', $4, $5)`,
		stID, common.Abnormal, t1, common.Normal, t2)
	require.NoError(t, err)
	_, err = legacyDB.Exec(`insert into rpi_status_log(station_id, cpu_temp, timestamp) values ($1, 48.2, $2)`, stID, t1)
	require.NoError(t, err)

	// Point TideDB temporarily at legacyDB to test MigrateLegacyData directly.
	origDB := TideDB
	TideDB = legacyDB
	t.Cleanup(func() { TideDB = origDB })

	report, err := MigrateLegacyData(false)
	require.NoError(t, err)
	require.Len(t, report.ItemTables, 2)
	require.NotNil(t, report.StatusLog)
	require.True(t, report.StatusLog.OK)
	require.EqualValues(t, 2, report.StatusLog.SourceRows)
	require.NotNil(t, report.RpiStatus)
	require.True(t, report.RpiStatus.OK)
	require.EqualValues(t, 1, report.RpiStatus.SourceRows)

	// Running migration a second time must be a clean idempotent no-op.
	report2, err := MigrateLegacyData(false)
	require.NoError(t, err)
	for _, check := range report2.ItemTables {
		require.EqualValues(t, 0, check.Migrated)
		require.True(t, check.OK)
	}

	// Verify active vs soft-deleted items and rpi_cpu_temp.
	active, err := GetItems(stID)
	require.NoError(t, err)
	require.Len(t, active, 2) // water_level + rpi_cpu_temp; retired_sensor is soft-deleted

	hisRetired, err := GetDataHistory(stID, "retired_sensor", 0, 0)
	require.NoError(t, err)
	require.Len(t, hisRetired, 1)
	require.Equal(t, 42.0, hisRetired[0].Value)

	hisCPU, err := GetDataHistory(stID, "rpi_cpu_temp", 0, 0)
	require.NoError(t, err)
	require.Len(t, hisCPU, 1)
	require.Equal(t, 48.2, hisCPU[0].Value)
}

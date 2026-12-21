package db

import (
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

// LegacyTableCheck summarizes source vs migrated row counts for one legacy table.
type LegacyTableCheck struct {
	Table       string `json:"table"`
	SourceRows  int64  `json:"source_rows"`
	Migrated    int64  `json:"migrated_rows"`
	TargetTotal int64  `json:"target_total"`
	OK          bool   `json:"ok"`
}

// MigrationReport records the result of upgrading the schema and copying/verifying legacy tables.
type MigrationReport struct {
	ItemTables []LegacyTableCheck `json:"item_tables"`
	StatusLog  *LegacyTableCheck  `json:"status_log,omitempty"`
	RpiStatus  *LegacyTableCheck  `json:"rpi_status,omitempty"`
}

func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func tableExists(tx *sql.Tx, tableName string) (bool, error) {
	var reg sql.NullString
	err := tx.QueryRow(`select to_regclass($1)::text`, "public."+quoteIdent(tableName)).Scan(&reg)
	if err != nil {
		return false, err
	}
	return reg.Valid && reg.String != "", nil
}

func columnExists(tx *sql.Tx, tableName, colName string) (bool, error) {
	var exists bool
	err := tx.QueryRow(
		`select exists (
			select 1 from information_schema.columns
			 where table_schema = 'public' and table_name = $1 and column_name = $2
		)`,
		tableName, colName,
	).Scan(&exists)
	return exists, err
}

// UpgradeSchemaTx idempotently upgrades an older tide_server database schema in-place
// while keeping all legacy data tables, item_status_log, and rpi_status_log intact.
func UpgradeSchemaTx(tx *sql.Tx) error {
	stmts := []string{
		`alter table stations add column if not exists client_log_id uuid`,
		`alter table stations add column if not exists acked_data_seq bigint not null default 0`,
		`alter table stations add column if not exists acked_status_seq bigint not null default 0`,
		`alter table stations add column if not exists sync_token varchar not null default ''`,
		`alter table upstreams add column if not exists log_id uuid`,
		`alter table upstreams add column if not exists data_cursor bigint not null default 0`,
		`alter table upstreams add column if not exists status_cursor bigint not null default 0`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}

	hasItemID, err := columnExists(tx, "items", "id")
	if err != nil {
		return err
	}
	if !hasItemID {
		// Drop old primary key and device cascade FK before switching primary key to items.id.
		var oldPK sql.NullString
		if err = tx.QueryRow(`
			select conname from pg_constraint
			 where conrelid = 'public.items'::regclass and contype = 'p'`,
		).Scan(&oldPK); err != nil && err != sql.ErrNoRows {
			return err
		}

		deviceFKs, err := queryAll(tx, func(rows *sql.Rows, name *string) error {
			return rows.Scan(name)
		}, `select conname from pg_constraint
			 where conrelid = 'public.items'::regclass and contype = 'f' and confrelid = 'public.devices'::regclass`)
		if err != nil {
			return err
		}
		for _, fk := range deviceFKs {
			if _, err = tx.Exec(`alter table items drop constraint ` + quoteIdent(fk)); err != nil {
				return err
			}
		}
		if oldPK.Valid {
			if _, err = tx.Exec(`alter table items drop constraint ` + quoteIdent(oldPK.String)); err != nil {
				return err
			}
		}

		upgradeItems := []string{
			`alter table items add column id integer generated always as identity`,
			`alter table items add column if not exists deleted_at timestamptz`,
			`alter table items alter column device_name drop not null`,
			`alter table items alter column device_name drop default`,
			`update items set device_name = null where device_name = ''`,
			`alter table items add primary key (id)`,
			`alter table items add constraint items_station_id_name_key unique (station_id, name)`,
		}
		for _, stmt := range upgradeItems {
			if _, err = tx.Exec(stmt); err != nil {
				return err
			}
		}
	} else {
		if _, err = tx.Exec(`alter table items add column if not exists deleted_at timestamptz`); err != nil {
			return err
		}
	}

	postDDL := []string{
		`create index if not exists items_active_station_idx on items (station_id) where deleted_at is null`,
		`create table if not exists item_data (
			item_id     integer          not null references items (id) on delete cascade,
			recorded_at timestamptz      not null,
			value       double precision not null,
			seq         bigint generated always as identity,
			primary key (item_id, recorded_at)
		)`,
		`create unique index if not exists item_data_seq_idx on item_data (seq)`,
		`create table if not exists status_events (
			seq        bigint generated always as identity primary key,
			station_id uuid        not null references stations (id) on delete cascade,
			item_name  varchar     not null default '',
			changed_at timestamptz not null,
			status     varchar     not null,
			detail     text        not null default '',
			unique (station_id, item_name, changed_at, status)
		)`,
		`create index if not exists status_events_changed_at_idx on status_events (changed_at desc, seq desc)`,
		`create index if not exists status_events_lookup_idx on status_events (station_id, item_name, changed_at desc, seq desc)`,
		`create table if not exists sync_state (
			id             integer primary key check (id = 1),
			log_id         uuid   not null,
			config_version bigint not null default 1
		)`,
		`create table if not exists upstream_sync_scopes (
			upstream_id   integer not null references upstreams on delete cascade,
			station_id    uuid    not null,
			item_name     varchar not null default '',
			status_synced boolean not null default false,
			data_synced   boolean not null default false,
			primary key (upstream_id, station_id, item_name)
		)`,
	}
	for _, stmt := range postDDL {
		if _, err = tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func discoverLegacyItemTables(tx *sql.Tx) ([]string, error) {
	return queryAll(tx, func(rows *sql.Rows, name *string) error {
		return rows.Scan(name)
	}, `
		select c.table_name
		  from information_schema.columns c
		  join information_schema.tables t
		    on t.table_schema = c.table_schema and t.table_name = c.table_name
		 where c.table_schema = 'public'
		   and t.table_type = 'BASE TABLE'
		   and c.table_name not in (
		       'stations', 'devices', 'items', 'item_data', 'status_events', 'sync_state',
		       'device_record', 'upstreams', 'upstream_stations', 'upstream_sync_scopes', 'users',
		       'permissions_item_data', 'permissions_camera_status',
		       'item_status_log', 'rpi_status_log',
		       'station_info_gloss_all', 'station_sea_level'
		   )
		 group by c.table_name
		having string_agg(c.column_name, ',' order by c.column_name) = 'station_id,timestamp,value'
		 order by c.table_name`)
}

// MigrateLegacyData upgrades the Postgres schema if needed and copies (or verifies, when verifyOnly=true)
// all legacy per-item tables, item_status_log, and rpi_status_log into the unified tables.
// Existing legacy tables are never dropped so operators can verify before cleanup.
func MigrateLegacyData(verifyOnly bool) (*MigrationReport, error) {
	tx, err := TideDB.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if !verifyOnly {
		if err = UpgradeSchemaTx(tx); err != nil {
			return nil, fmt.Errorf("upgrade schema: %w", err)
		}
		if _, err = tx.Exec(`select pg_advisory_xact_lock($1)`, ingestAdvisoryLockKey); err != nil {
			return nil, err
		}
	}

	report := &MigrationReport{}

	itemTables, err := discoverLegacyItemTables(tx)
	if err != nil {
		return nil, fmt.Errorf("discover legacy tables: %w", err)
	}

	for _, tbl := range itemTables {
		qt := quoteIdent(tbl)
		var inserted int64
		if !verifyOnly {
			// Insert soft-deleted items for historical series no longer present in active configuration.
			if _, err = tx.Exec(fmt.Sprintf(`
				insert into items(station_id, name, deleted_at)
				select distinct src.station_id, $1, now()
				  from %s src
				  join stations st on st.id = src.station_id
				on conflict (station_id, name) do nothing`, qt), tbl); err != nil {
				return nil, fmt.Errorf("ensure items for %s: %w", tbl, err)
			}

			res, execErr := tx.Exec(fmt.Sprintf(`
				insert into item_data(item_id, recorded_at, value)
				select i.id, src.timestamp, src.value
				  from %s src
				  join items i on i.station_id = src.station_id and i.name = $1
				 order by src.timestamp asc
				on conflict (item_id, recorded_at) do nothing`, qt), tbl)
			if execErr != nil {
				return nil, fmt.Errorf("migrate table %s: %w", tbl, execErr)
			}
			inserted, _ = res.RowsAffected()
		}

		var srcCount, targetTotal int64
		if err = tx.QueryRow(fmt.Sprintf(`
			select count(*) from (
				select distinct src.station_id, src.timestamp
				  from %s src
				  join stations st on st.id = src.station_id
			) s`, qt)).Scan(&srcCount); err != nil {
			return nil, fmt.Errorf("count legacy table %s: %w", tbl, err)
		}
		if err = tx.QueryRow(
			`select count(*) from item_data d join items i on i.id = d.item_id where i.name = $1`, tbl,
		).Scan(&targetTotal); err != nil {
			return nil, fmt.Errorf("count migrated item_data %s: %w", tbl, err)
		}

		check := LegacyTableCheck{
			Table:       tbl,
			SourceRows:  srcCount,
			Migrated:    inserted,
			TargetTotal: targetTotal,
			OK:          targetTotal >= srcCount,
		}
		report.ItemTables = append(report.ItemTables, check)
		slog.Info("Legacy item table check", "table", tbl, "source_distinct", srcCount, "inserted", inserted, "target_total", targetTotal, "ok", check.OK)
		if !check.OK {
			return nil, fmt.Errorf("verification failed for %s: source=%d > target=%d", tbl, srcCount, targetTotal)
		}
	}

	if ok, err := tableExists(tx, "item_status_log"); err != nil {
		return nil, err
	} else if ok {
		var inserted int64
		if !verifyOnly {
			res, execErr := tx.Exec(`
				insert into status_events(station_id, item_name, changed_at, status, detail)
				select l.station_id, l.item_name, l.changed_at, l.status, ''
				  from item_status_log l
				  join stations st on st.id = l.station_id
				 order by l.changed_at asc, l.row_id asc
				on conflict (station_id, item_name, changed_at, status) do nothing`)
			if execErr != nil {
				return nil, fmt.Errorf("migrate item_status_log: %w", execErr)
			}
			inserted, _ = res.RowsAffected()
		}
		var srcCount, targetTotal int64
		if err = tx.QueryRow(`
			select count(*) from (
				select distinct l.station_id, l.item_name, l.changed_at, l.status
				  from item_status_log l
				  join stations st on st.id = l.station_id
			) s`).Scan(&srcCount); err != nil {
			return nil, err
		}
		if err = tx.QueryRow(`select count(*) from status_events where item_name != ''`).Scan(&targetTotal); err != nil {
			return nil, err
		}
		check := LegacyTableCheck{
			Table:       "item_status_log",
			SourceRows:  srcCount,
			Migrated:    inserted,
			TargetTotal: targetTotal,
			OK:          targetTotal >= srcCount,
		}
		report.StatusLog = &check
		slog.Info("Legacy item_status_log check", "source_distinct", srcCount, "inserted", inserted, "target_total", targetTotal, "ok", check.OK)
		if !check.OK {
			return nil, fmt.Errorf("verification failed for item_status_log: source=%d > target=%d", srcCount, targetTotal)
		}
	}

	if ok, err := tableExists(tx, "rpi_status_log"); err != nil {
		return nil, err
	} else if ok {
		var inserted int64
		if !verifyOnly {
			if _, err = tx.Exec(`
				insert into devices(station_id, name)
				select distinct r.station_id, 'system'
				  from rpi_status_log r
				  join stations st on st.id = r.station_id
				on conflict (station_id, name) do nothing`); err != nil {
				return nil, fmt.Errorf("ensure system device for rpi_cpu_temp: %w", err)
			}
			if _, err = tx.Exec(`
				insert into items(station_id, name, type, device_name, available)
				select distinct r.station_id, 'rpi_cpu_temp', 'cpu_temp', 'system',
				       case when st.upstream then ''::hstore else hstore('0', NULL) end
				  from rpi_status_log r
				  join stations st on st.id = r.station_id
				on conflict (station_id, name) do nothing`); err != nil {
				return nil, fmt.Errorf("ensure rpi_cpu_temp item: %w", err)
			}
			res, execErr := tx.Exec(`
				insert into item_data(item_id, recorded_at, value)
				select i.id, r.timestamp, r.cpu_temp
				  from rpi_status_log r
				  join items i on i.station_id = r.station_id and i.name = 'rpi_cpu_temp'
				 order by r.timestamp asc
				on conflict (item_id, recorded_at) do nothing`)
			if execErr != nil {
				return nil, fmt.Errorf("migrate rpi_status_log: %w", execErr)
			}
			inserted, _ = res.RowsAffected()
		}
		var srcCount, targetTotal int64
		if err = tx.QueryRow(`
			select count(*) from (
				select distinct r.station_id, r.timestamp
				  from rpi_status_log r
				  join stations st on st.id = r.station_id
			) s`).Scan(&srcCount); err != nil {
			return nil, err
		}
		if err = tx.QueryRow(
			`select count(*) from item_data d join items i on i.id = d.item_id where i.name = 'rpi_cpu_temp'`,
		).Scan(&targetTotal); err != nil {
			return nil, err
		}
		check := LegacyTableCheck{
			Table:       "rpi_status_log",
			SourceRows:  srcCount,
			Migrated:    inserted,
			TargetTotal: targetTotal,
			OK:          targetTotal >= srcCount,
		}
		report.RpiStatus = &check
		slog.Info("Legacy rpi_status_log check", "source_distinct", srcCount, "inserted", inserted, "target_total", targetTotal, "ok", check.OK)
		if !check.OK {
			return nil, fmt.Errorf("verification failed for rpi_status_log: source=%d > target=%d", srcCount, targetTotal)
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if !verifyOnly {
		if _, err = EnsureSyncState(); err != nil {
			return nil, err
		}
	}
	return report, nil
}

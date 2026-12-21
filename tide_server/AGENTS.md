# tide_server (central API)

## Layout
- `main.go`: server entrypoint, `-migrate` / `-migrate-verify-only` CLI, and startup flow.
- `controller/`: HTTP/WebSocket handlers (`router.go`), unified status/data APIs (`log.go`, `station.go`), and temporary legacy v1 handlers (`station_sync.go`, `sync_server.go`, `sync_client*.go`).
- `syncstation/`: HTTP Upgrade station sync ingress (`POST /sync/station`), session registry, and live snapshot proxy.
- `relay/`: stateless HTTP relay server (`GET /relay/config`, `GET /relay/feed`, `POST /relay/backfill`) and downstream pull client (`upstream_sync_scopes` ledger) with v1 404 fallback.
- `db/`: PostgreSQL data access (`items`, `item_data`, `status_events`, `sync_state`, unified `Ingest` in `ingest.go`, legacy migration in `migrate.go`). `queryAll` in `query.go` is the helper for multi-row queries.
- `auth/`: JWT user manager and Postgres permission checks.
- `global/`: config loading and shared runtime state.
- `test/`: integration-test database setup.
- `schema.sql`: baseline PG 14+ schema; `docs/server/api-guide.md`: endpoint usage guide.

## Rules
- A new or changed endpoint needs its role/permission check in `router.go` and an entry in
  `docs/server/api-guide.md`.
- SQL always uses placeholders (`$1`); only identifiers that the code itself defines may be concatenated.
- Schema changes must stay PostgreSQL 14 compatible (e.g. avoid PG 15+ `UNIQUE NULLS NOT DISTINCT`), go into
  `schema.sql`, and have an idempotent migration step in `db/migrate.go`.
- Every ingest path into `item_data` or `status_events` must go through `db.Ingest` under `pg_advisory_xact_lock`
  with idempotent `on conflict do nothing`.
- `controller/`, `db/`, `syncstation/`, and `relay/` tests are integration tests (see the root `AGENTS.md`);
  the test setup disables SMTP, keep it that way.

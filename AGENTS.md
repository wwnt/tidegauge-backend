# Tide Gauge Monorepo

One Go module (`tide`, see `go.mod` for the Go version). Stations run `tide_client`, which reads sensors, stores
readings in SQLite and uploads them to a central `tide_server` (Postgres). Servers can relay data to each other.

## Modules
- `tide_server/`: central API/auth/sync + Postgres schema and `-migrate` legacy migration tool.
- `tide_client/`: edge collector + device drivers + 4-table SQLite storage (Linux only).
- `uart-tcp-forward/`: serial device ↔ TCP bridge utility.
- `internal/`: shared packages across modules (`common`, `custype`, `digest`, `gnsssync`, `lifecycle`, `pubsub`, `syncwire`, `upstreamauth`).
- `arduino/`: SDI-12 bridge firmware and protocol notes.
- `docs/`: guides and references, indexed in `docs/README.md`. `resources/`: diagrams and screenshots.

Each module has its own `AGENTS.md` with its layout and rules.

## Sync & Storage
- **Unified Schema**: Both SQLite and Postgres use four core tables: `items`, `item_data`, `status_events`, and `sync_state` (no dynamic per-item tables, no `rpi_status_log`, no `row_id` primary keys). Raspberry Pi CPU temperature is an ordinary item (`rpi_cpu_temp`).
- **Station Sync (`POST /sync/station`)**: HTTP Upgrade + `yamux` carrying compact binary columnar batches (`internal/syncwire`) with 16-byte acks (`tide_client/controller/sync_client.go`, `tide_server/syncstation/server.go`) plus reverse ONVIF snapshot streams.
- **Relay Sync (`GET /relay/config`, `GET /relay/feed`, `POST /relay/backfill`)**: Stateless HTTP metadata snapshot + cursor-based long-polling binary feed + index-backed scoped backfill (`tide_server/relay/`, tracked per upstream in `upstream_sync_scopes`). All Postgres writes go through `db.Ingest` / `db.IngestBackfill` under `pg_advisory_xact_lock`.
- **Temporary v1 coexistence on `tide_server`**: Legacy v1 ingress (`tide_server/controller/station_sync.go`, `sync_server.go`) and downstream fallback (`sync_client.go` on HTTP 404) are retained during rollout, writing into the same unified Postgres tables.
- Spec: `docs/protocols/sync-v2-protocol.md`.

## Commands
- Build and check: `go build ./... && go vet ./...`; format with `gofmt`.
- Unit tests: `go test ./...`. Use `-race` for `internal/...` and `tide_client/...`.
- Server integration tests need a real Postgres (`tide_server/config.test.json`) and are opt-in:
  `TIDE_RUN_INTEGRATION_TESTS=1 go test ./tide_server/...`. Without the variable those packages report `ok`
  without running anything.
- Linux-only code is not compiled on other hosts; type-check it with `GOOS=linux GOARCH=arm64 go vet ./tide_client/...`.

## Conventions
- A build or test failure is a real failure: diagnose it; do not attribute it to the environment.
- Do not set `GOCACHE` to a path under this repo and do not create a `.gocache/` directory in the workspace.
- Keep scratch files outside the repo.
- Real configs are gitignored (`tide_server/*.json`, `tide_client/configs_backup/`) and hold credentials: never
  commit them or print their secrets. Only `config.template.json` files belong in Git.
- Tests must not reach outside the machine (no real mail, no real stations).
- `.go`, `.sh`, `go.mod` and `go.sum` are LF (`.gitattributes`); some Markdown files are CRLF, so keep a
  file's existing line endings when editing it.
- When behaviour or config changes, update the matching page under `docs/` in the same change.

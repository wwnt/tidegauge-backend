- [1. Prerequisite](#1-prerequisite)
- [2. Install third party](#2-install-third-party)
- [3. Init postgresql database](#3-init-postgresql-database)
- [4. Build](#4-build)
    - [4.1. Windows or Linux](#41-windows-or-linux)
    - [4.2. Docker](#42-docker)
- [5. Run](#5-run)
    - [5.1. Linux Service](#51-linux-service)
    - [5.2. Windows Service](#52-windows-service)
    - [5.3. Docker](#53-docker)
- [6. Station & Relay Sync](#6-station--relay-sync)

# 1. Prerequisite

- Postgresql (14 or newer)
- Syncthing
- Keycloak (optional; built-in JWT login is used if `keycloak.base_path` is empty)

# 2. Install third party

## 2.1. Postgresql

Following https://www.postgresql.org/download/

## 2.2. Keycloak

Following https://www.keycloak.org/guides#getting-started

Edit `conf/keycloak.conf` to use postgresql as database.

Create a realm named `tidegauge` and a client named `myclient`.

Disable some required actions:

![keycloak_actions](../resources/keycloak_actions.jpg)

## 2.3. Syncthing

Following https://docs.syncthing.net/users/autostart.html

# 3. Init postgresql database

Fresh installation:

`psql -d tidegauge -U postgres -f tide_server/schema.sql`

Upgrading an existing deployment from per-item tables (`item_status_log`, `rpi_status_log`, per-item data tables) to the unified schema (`items`, `item_data`, `status_events`, `sync_state`):

`./tide_server -migrate -config config.json`

`-migrate` upgrades columns/tables idempotently, copies all historical item data, status logs, and Raspberry Pi CPU temperatures into the unified tables, verifies row counts, and leaves legacy tables untouched for manual inspection/cleanup. Use `-migrate-verify-only` to re-check counts without modifying data.

`schema.sql` creates a built-in super admin, `tgm-admin`, with the initial password `123456`.
When the server runs without Keycloak (no `keycloak.base_path` in the config, i.e. local JWT login),
that account can log in right away: **change its password immediately after the first login**
(`POST /editUser` with the new password). The server logs a `SECURITY` error at every start
while the default password is still in use.

# 4. Build

## 4.1. Windows or Linux

`go build ./tide_server`

```shell
$ ./tide_server -h
Usage of ./tide_server:
  -config string
        Config file (default "config.json")
  -debug
        debug mode (default true)
  -dir string
        working dir (default ".")
  -migrate
        upgrade Postgres schema and migrate legacy tables, then exit
  -migrate-verify-only
        verify legacy migration counts without writing, then exit
```

## 4.2. Docker

```shell
docker build -f tide_server/Dockerfile -t wwnt/tide-server .
```

# 5. Run

## 5.1. Linux Service

```shell
cp tidegauge.service /etc/systemd/system
sudoedit /etc/systemd/system/tidegauge.service
# change USER,GROUP,WorkingDirectory,ExecStart to your own
```

## 5.2. Windows Service

```shell
New-Service -Name "tide" -BinaryPathName "E:\tide\tide_server.exe -dir E:\tide" -StartupType "AutomaticDelayedStart"
```

## 5.3. Docker

```yaml
version: "3"
services:
  tide-server:
    image: wwnt/tide-server
    container_name: tide-server
    volumes:
      - ./docker:/var/tide_server
    ports:
      - "7100:7100"
      - "7102:7102"
    restart: unless-stopped
```

# 6. Station & Relay Sync

Station sync and server-to-server relay both share the `listen` HTTP port:

- `POST /sync/station`: station sync HTTP Upgrade + `yamux` carrying compact binary columnar batches and reverse camera snapshot streams (`tide_server/syncstation/`). Supports optional per-station `stations.sync_token` bearer verification via `X-Station-Identifier` + `Authorization: Bearer <token>`.
- `GET /sync/gnss/manifest` & `PUT /sync/gnss/file`: stateless HTTP manifest reconciliation and verified atomic GNSS file upload (`tide_server/gnsssync/`), enabled when `tide.gnss.storage` is configured. Uses `X-Station-Identifier` + `Authorization: Bearer <token>` (station-specific `tide.gnss.stations.<id>.token` or fallback to local `stations.sync_token`).
- `GET /relay/config` & `GET /relay/feed`: stateless HTTP config snapshot + cursor-based long-poll relay endpoints (`tide_server/relay/`). Downstream authenticates via `POST /login` and passes `Authorization: Bearer <access_token>`.
- `tide.listen` & `POST /sync`: temporary legacy v1 ingress kept during rollout; both write into the unified `db.Ingest` pipeline.
- Optional `external_sea` config (`proxy`, `ioc_interval_min` default `10`, `gloss_interval_hours` default `12`, `sate_altimetry_dir`): controls background IOC/GLOSS refreshes, `GET /IOCHistory` proxying, and static `<tableName>.json.gz` / `.json` files served by `GET /getSeaLevelList` (replacing the legacy `sate_altimetry` Postgres database). When `proxy` is empty, standard `HTTP_PROXY`/`HTTPS_PROXY` environment variables apply (or direct connection).

Related docs:

- [Server API guide](../docs/server/api-guide.md)
- [Station & Relay Sync protocol](../docs/protocols/sync-v2-protocol.md)

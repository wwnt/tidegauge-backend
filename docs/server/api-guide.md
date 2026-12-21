# Server API Guide

Purpose: explain authentication, error format, REST resource endpoints, historical data access, and WebSocket streams on `tide_server`.

Audience: API consumers, frontend developers, integrators, and operators.

Related Docs: [tide_server guide](../../tide_server/README.md), [Documentation index](../README.md)

---

## Conventions

- **Content-Type**: All JSON request and response bodies use `application/json; charset=utf-8`.
- **Empty collections**: List endpoints always return `[]` (never `null`); map endpoints return `{}`.
- **Write responses**: `POST` create endpoints return `201 Created` with the created resource (including generated `id`); `PUT` update endpoints return `200 OK` with the updated resource; `DELETE` and batch actions return `204 No Content`.
- **Error responses (RFC 9457 Problem Details)**: All API errors return `Content-Type: application/problem+json; charset=utf-8` with:

```json
{
  "type": "about:blank",
  "title": "Conflict",
  "status": 409,
  "detail": "station identifier already exists",
  "code": "station_identifier_exists"
}
```

## Authentication

Before calling authenticated endpoints, request an `access_token` via `POST /auth/login` with JSON `{"username", "password"}` and include it as:

```
Authorization: Bearer <access_token>
```

### Auth Status Codes & Local JWT Persistence

- `401 Unauthorized` (`unauthorized` / `invalid_credentials`): missing, malformed, invalid, or expired token (or invalid credentials on `POST /auth/login`). Clients should prompt for re-authentication.
- `403 Forbidden` (`forbidden` / `account_disabled` / `upstream_station_readonly`): valid authenticated token, but the account is disabled or lacks permission for the requested admin route, station, item (`/data/history`, `/status/intervals`), or camera (`/stations/{station_id}/cameras/{name}/live-snapshot`, `/stations/{station_id}/cameras/{name}/snapshots`). Clients should keep the session active and display a permission error.
- Configure `jwt.secret` (at least 32 random characters recommended for HS256) and `jwt.expire` (seconds, default `21600`) in `config.json` so active sessions survive `tide_server` restarts. If `jwt.secret` is omitted, the server falls back to an ephemeral random key on startup.

---

## Endpoints

### 1. Auth
- `POST /auth/login` (public): JSON `{"username", "password"}` → `200` `{"access_token", "token_type", "expires_in"}`.
- `POST /auth/register` (public): JSON `{"username", "email", "password"}` → `201` created disabled user (`409` `username_exists` on duplicate).
- `GET /auth/me` (auth): returns the current user (`username`, `email`, `role`, `live_camera`).
- `PUT /auth/me` (auth): JSON `{"email", "password?"}` → `200` updated user.

### 2. Stations, Devices & Items
- `GET /stations/public` (public): returns active stations (`deleted_at IS NULL`) with non-sensitive overview fields only (`id`, `name`, `location`) for unauthenticated display (e.g. login page map).
- `GET /stations` (auth): returns active stations (`deleted_at IS NULL`) with `id`, `identifier`, `name`, `ip_addr`, `location`, `partner`, `status`, `status_changed_at`, `cameras` (always an array), `upstream`.
- `POST /stations` (admin): JSON `{"identifier", "name", "location", "partner"}` → `201` created station with generated `id` (`409` `station_identifier_exists` on duplicate).
- `PUT /stations/{station_id}` (admin): JSON `{"identifier?", "name", "location", "partner"}` → `200` updated station (`404` if not found).
- `DELETE /stations/{station_id}` (admin): soft-deletes a local station → `204 No Content`.
- `GET /devices` (auth): optional `station_id` query param → `200` device list.
- `GET /device-records` (auth): returns device maintenance records.
- `POST /device-records` (admin): JSON `{"station_id", "device_name", "record"}` → `201` created record with `id`, `created_at`, `updated_at`, `version`.
- `PUT /device-records/{id}` (admin): JSON `{"record"}` → `200` updated record.
- `GET /items` (auth): optional `station_id` query param → returns active items (`deleted_at IS NULL`):

```json
[
  {
    "id": 12,
    "station_id": "1048a910-2a2b-11eb-9abd-d89ef3266df6",
    "name": "location1_rain_gauge",
    "type": "rain_volume",
    "device_name": "地点1雨量",
    "status": "NoStatus",
    "status_changed_at": 1729589919395,
    "available": true
  }
]
```

On Raspberry Pi stations with `vcgencmd`, CPU temperature appears as an item under `device_name: "system"`, `type: "cpu_temp"`, `name: "rpi_cpu_temp"`.

### 3. Telemetry (`GET /data/history`, `GET /status/events`, `GET /status/intervals`)
- `GET /data/history` (auth): retrieves non-null time-series values from `item_data`.
  - Parameters: `item_id` (integer item ID from `GET /items`) **OR** (`station_id` + `item_name`), plus `start` and `end` (Unix ms; passing both `0` or omitting returns the single latest reading).
  - Response: `[{"val": 0, "msec": 1724411007076}, ...]`
- `GET /status/events` (auth): cursor-paginated history of station and item status transitions, filtered by user permissions for non-admins.
  - Query params: `station_id`, `item_name`, `scope` (`all` | `station` | `item`), `start`, `end`, `before` (`<changed_at_ms>:<seq>`), `limit` (`1..100`, default `20`).
  - Response: `{"items": [...], "next_cursor": "...", "has_more": false}`
- `GET /status/intervals` (auth): pairs consecutive status transitions into continuous intervals over `[start, end]`.
  - Parameters: `station_id` (required UUID), `item_name` (optional; omit or `""` for station connection intervals), `start`, `end` (Unix ms).
  - Response: `[{"status": "Normal", "detail": "", "started_at": 1764200000000, "ended_at": 1764200100000}]`

### 4. Users, Permissions & Upstreams
- `GET /users` (admin): optional `application=true` for pending applicants → `200` user array.
- `POST /users` (admin): JSON `{"username", "email", "password", "role", "live_camera"}` → `201` created user.
- `PUT /users/{username}` (admin): JSON `{"email", "password?", "role", "live_camera"}` → `200` updated user.
- `DELETE /users/{username}` (admin): deletes a non-superadmin user → `204 No Content`.
- `POST /users/batch-delete` (admin): JSON `{"usernames": [...]}` → `204 No Content`.
- `POST /users/applications/approve` (admin): JSON `{"usernames": [...]}` → `204 No Content`.
- `GET /permissions` (auth) & `PUT /permissions/{username}` (admin, JSON `{"scopes": {...}}`): item data permissions.
- `GET /camera-permissions` (auth) & `PUT /camera-permissions/{username}` (admin, JSON `{"scopes": {...}}`): historical camera snapshot permissions.
- `GET /upstreams`, `POST /upstreams`, `PUT /upstreams/{id}`, `DELETE /upstreams/{id}` (admin): upstream relay configs (passwords are never returned in responses; empty `password` on `PUT` retains the stored password).

### 5. Cameras
- `GET /stations/{station_id}/cameras/{name}/live-snapshot` (auth + `live_camera` or admin): returns `image/jpeg` live snapshot (`503` `station_offline` if station disconnected).
- `GET /stations/{station_id}/cameras/{name}/snapshots` (auth + camera permission or admin): optional `after` (Unix ms) → returns `[{"millisecond": ..., "img": "<base64>"}]`.

### 6. External Sea Data (Public BigScreen)
- `GET /sea/altimetry/{table_name}`: static satellite altimetry JSON (supports pre-compressed `.json.gz` passthrough with `immutable` caching).
- `GET /sea/levels`, `GET /sea/gloss`, `GET /sea/sonel`, `GET /sea/psmsl`: cached global tide/sea-level reference datasets.
- `GET /sea/ioc/{code}/history`: recent IOC station history tuples `[[timestamp, value], ...]`.

### 7. WebSocket Streams
- `GET /ws/global`: pushes live status change frames `{"type": "StatusEvent", "body": {"seq", "station_id", "identifier", "item_name", "status", "detail", "changed_at"}}` and silent refresh signals `{"type": "Resync"}` after upstream config changes or historical status catch-up completes.
- `GET /ws/data`: accepts subscription maps `{station_id: [item_name, ...]}` and streams live readings.

### 8. Server-to-Server Relay & Compatibility Routes
- `GET /relay/config` (auth): pure metadata & sequence watermark snapshot filtered by caller permissions (strict CQRS, no live status).
- `GET /relay/feed` (auth): long-poll binary incremental stream (`data_after`, `status_after`, `cfg_ver`, `wait`, `limit`).
- `POST /relay/backfill` (auth): stateless, index-backed binary pagination for historical `status` or `data` of newly authorized `(station_id, item_name)` targets (enforces permissions with `403` on unauthorized targets and `tide.data_delay_sec` on `data`).
- `POST /login` (form-urlencoded) and `GET /cameraLatestSnapshot` (`station_id`, `name`, `after` query params) are retained for upstream/downstream `tide_server` relay interoperability alongside `/sync/*` and `/relay/*`.

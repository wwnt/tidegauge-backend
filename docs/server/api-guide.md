# Server API Guide

Purpose: explain authentication, historical data access, and status event/interval queries against the `tide_server` HTTP/WebSocket API.

Audience: API consumers, frontend developers, integrators, and operators.

Related Docs: [tide_server guide](../../tide_server/README.md), [Documentation index](../README.md)

---

## Prerequisites

Before calling authenticated endpoints, request an `access_token` via `POST /login` and include it as:

```
Authorization: Bearer <access_token>
```

---

## Key Endpoints

### 1. `POST /login`
Authenticates a user (`username`, `password` form params) and returns `{"access_token", "expires_in", "token_type"}`.

### 2. `GET /listStation`
Returns active stations (`deleted_at IS NULL`) with `id`, `identifier`, `name`, `ip_addr`, `location`, `partner`, `status`, `status_changed_at`, `cameras`, `upstream`.

### 3. `GET /listItem`
Query param: `station_id` (optional). Returns active items (`deleted_at IS NULL`):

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

### 4. `GET /dataHistory`
Retrieves non-null time-series values from `item_data`:
- Parameters: `item_id` (integer item ID from `listItem`) **OR** (`station_id` + `item_name`), plus `start` and `end` (Unix ms; passing both `0` or omitting returns the single latest reading).
- Response:

```json
[
  { "val": 0, "msec": 1724411007076 },
  { "val": 0, "msec": 1724411097075 }
]
```

### 5. `GET /statusEvents`
Cursor-paginated history of both station online/offline transitions (`item_name == ""`) and item status transitions (`item_name != ""`), filtered by user permissions for non-admins:
- Query parameters:
  - `station_id` (optional UUID)
  - `item_name` (optional)
  - `scope`: `all` (default) | `station` | `item`
  - `start`, `end` (optional Unix ms)
  - `before`: cursor `<changed_at_ms>:<seq>` from `next_cursor`
  - `limit`: `1..100` (default `20`)
- Response:

```json
{
  "items": [
    {
      "seq": 42,
      "station_id": "1048a910-2a2b-11eb-9abd-d89ef3266df6",
      "item_name": "location1_water_level",
      "status": "Abnormal",
      "detail": "non-finite",
      "changed_at": 1764200100000
    }
  ],
  "next_cursor": "1764200100000:42",
  "has_more": false
}
```

### 6. `GET /statusIntervals`
Pairs consecutive status transitions into continuous intervals over `[start, end]` for charting outage bands or computing uptime:
- Parameters: `station_id` (required UUID), `item_name` (optional; omit or `""` for station connection intervals), `start` (optional Unix ms), `end` (optional Unix ms).
- Response:

```json
[
  { "status": "Normal", "detail": "", "started_at": 1764200000000, "ended_at": 1764200100000 },
  { "status": "Abnormal", "detail": "timeout", "started_at": 1764200100000, "ended_at": 1764200400000 }
]
```

### 7. `GET /itemStatusLogs` (compatibility)
Legacy page-numbered endpoint (`page_num`, `page_size`) backed by `status_events WHERE item_name != ''`. Prefer `/statusEvents` for new frontend code.

### 8. `GET /ws/global` and `GET /ws/data`
- `/ws/global` pushes unified status change frames: `{"type": "StatusEvent", "body": {"seq", "station_id", "identifier", "item_name", "status", "detail", "changed_at"}}`.
- `/ws/data` accepts subscription maps `{station_id: [item_name, ...]}` and streams live readings.

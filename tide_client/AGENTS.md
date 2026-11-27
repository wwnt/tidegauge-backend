# tide_client (edge collector)

Runs unattended for years on Raspberry Pi stations with flaky links, power cuts and no RTC. Prefer changes that
recover by themselves and never block the collection loop.

## Layout
- `main_linux.go`: process entrypoint and lifecycle.
- `controller/`: wiring, device registration, RPi CPU temperature item (`rpi.go`), retention cleanup (`disk_clean.go`), and unified station sync (`sync_client.go`).
- `device/`: sensor/camera drivers (RS485, SDI-12, I2C, GPIO, ONVIF camera).
- `protocol/`: bus-level protocol implementations (`arduino`, `modbusrtu`, `sdi12`, `textline`).
- `connWrap/`: UART/TCP transport wrappers and the shared `Bus`.
- `db/`: 4-table SQLite persistence (`items`, `item_data`, `status_events`, `sync_state`) in `store.go`; `schema.sql` matches embedded schema.
- `global/`: config loading and shared runtime settings (`server` HTTP base URL).
- Config samples: `config.template.json` at module root; per-station bundles (`config.json` + `devices_*.json`)
  under `configs_backup/<station>/` (gitignored).

## Rules
- Several devices share one serial line. Every exchange goes through `connWrap.Bus`: `Lock`, `Write`, `Read`,
  `Unlock`. Do not read or write the transport directly.
- Transports reconnect on I/O errors, and the bus reopens one that stays silent (see "Automatic reopen of a silent
  connection" in `docs/client/config-reference.md`). Report a timeout as `connWrap.ErrTimeout` so this keeps working.
- Polling rounds must commit atomically through `db.RecordRound`; cleanup (`db.CleanOutdated`) must never delete
  unacknowledged rows (`seq > acked_*_seq`), using subquery `WHERE seq IN (... LIMIT ...)` for `mattn/go-sqlite3`.
- Hardware-specific files carry `//go:build linux` and have a `_stub.go` counterpart for other hosts.
- Drivers are tested against scripted connections, not hardware. A new driver or protocol change needs such a test.
- Config keys are documented in `docs/client/config-reference.md`, item names in `docs/client/item-name-reference.md`.

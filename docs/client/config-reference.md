# Client Config Reference

Purpose: describe `tide_client` runtime configuration and sample device config structure.

Audience: operators and developers working on station deployment or debugging local device setup.

Related Docs: [tide_client guide](../../tide_client/README.md), [Reverse SSH tunnel guide](reverse-ssh-tunnel.md), [SDI-12 noise mitigation](sdi-12-noise-mitigation.md)

<!-- TOC -->
* [Client Config Reference](#client-config-reference)
  * [config.json](#configjson)
  * [log_level](#log_level)
  * [listen](#listen)
  * [server](#server)
  * [identifier](#identifier)
  * [token](#token)
  * [db](#db)
    * [db.dsn](#dbdsn)
    * [db.hold_days](#dbhold_days)
  * [gnss](#gnss)
    * [gnss.ftp](#gnssftp)
    * [gnss.receiver](#gnssreceiver)
  * [cameras](#cameras)
    * [cameras.ftp](#camerasftp)
      * [cameras.ftp.path](#camerasftppath)
      * [cameras.ftp.hold_days](#camerasftphold_days)
    * [cameras.list](#cameraslist)
      * [cameras.list.camera1](#cameraslistcamera1)
        * [cameras.list.camera1.snapshot | username | password](#cameraslistcamera1snapshot--username--password)
  * [devices](#devices)
    * [devices.uart | tcp | gpio](#devicesuart--tcp--gpio)
* [devices_uart_arduino.json](#devices_uart_arduinojson)
  * [port | read_timeout | mode | model](#port--read_timeout--mode--model)
  * [config](#config)
  * [config.sdi12 | analog](#configsdi12--analog)
    * [config.sdi12[].model](#configsdi12model)
    * [config.sdi12[].config](#configsdi12config)
    * [OTT PLS-C plausibility windows](#ott-pls-c-plausibility-windows)
    * [config.analog[]](#configanalog)
* [devices_uart_rs485_modbus.json](#devices_uart_rs485_modbusjson)
  * [config[]](#config-1)
* [devices_gpio.json](#devices_gpiojson)
  * [config[]](#config-2)
<!-- TOC -->

## config.json

You can view the sample file `config.template.json`

## log_level

Controls the client log verbosity.

Supported values:

- `debug`
- `info`
- `warn`
- `error`

If omitted, the process falls back to the CLI default.

## listen

Http service listening address, used to provide pprof service, only useful to developers.
Leave it out to disable the listener.

## server

Backend server HTTP base URL including scheme (for example `http://192.168.1.3:7100`). Station sync upgrades over `POST /sync/station`.

## identifier

There may be multiple tide gauge stations connected to the backend server, so an identifier is needed to distinguish them.

## token

Optional bearer token sent as `Authorization: Bearer <token>` together with `X-Station-Identifier` on `POST /sync/station`. When the matching `stations.sync_token` column on `tide_server` is non-empty, the server validates it before accepting the HTTP Upgrade and rejects mismatches with `401 Unauthorized`.

## db

Sqlite Database configuration.

### db.dsn

This is also known as a DSN (Data Source Name) string. [Check the sqlite driver documentation](https://pkg.go.dev/github.com/mattn/go-sqlite3).

For deployed stations, use conservative SQLite parameters in the DSN:

- `_journal_mode=WAL`
- `_foreign_keys=on`

Example:

```json
"dsn": "file:data.db?_journal_mode=WAL&_foreign_keys=on"
```

These settings reduce the risk of database corruption during sudden power loss by keeping SQLite journaling enabled.
The sqlite driver uses `synchronous=NORMAL` and `busy_timeout=5000` by default, so a sudden power loss may lose
recent writes but should still keep the database file consistent. These settings cannot compensate for storage
devices or filesystems that do not reliably flush writes to persistent media.

### db.hold_days

The number of days (integer) to keep time-series data in the local SQLite database.
The sample configuration defaults to `90`, which is about 3 months.
The value is required and must be at least `1`; the client refuses to start without it
(a missing value used to mean "delete everything at every cleanup").

Cleanup runs at startup and daily, deleting expired rows from `item_data` and `status_events`
whose timestamps are older than `hold_days` **and** whose `seq` has already been
acknowledged by the server (`seq <= sync_state.acked_*_seq`). Unacknowledged rows are
never deleted by retention cleanup, so prolonged outages do not lose unsent backlog;
`items` (which caches each item's current status) and `sync_state` are never pruned.
SQLite can reuse space freed by deletions for later inserts, so deleting rows does not
necessarily shrink the database file.

The client does not change the database's `auto_vacuum` setting or execute `VACUUM`
or `incremental_vacuum`. Existing databases retain their configured mode. If file
compaction is needed, run the appropriate SQLite commands manually during maintenance.

## gnss

GNSS file collection configuration.

### gnss.ftp

Legacy/deprecated configuration for cleaning up a local Raspberry Pi FTP directory populated by
the receiver's built-in FTP Push. Leave `path` empty and `hold_days` set to `0` when using
`gnss.receiver` HTTP pull or direct SFTP push.

### gnss.receiver

Pulls finalized hourly `.T04` files (and optional on-the-fly RINEX `.zip` archives) from a local
Trimble Alloy receiver over HTTP and uploads missing or mismatched files directly to `tide_server`
over HTTPS without writing to the Raspberry Pi's local disk. Disabled when `url` is empty.

- `url`: Receiver HTTP base URL reachable from the Raspberry Pi (e.g. `http://192.168.1.106`).
- `username` / `password`: Receiver HTTP Basic Auth credentials.
- `session`: Receiver data logging session directory under `/Internal/` (e.g. `t04`, `wwnt`, `navitech`).
- `upload_rinex`: Whether to also request and upload `Zipped-RNX-MIX` archives (default `true`).
- `rinex_version`: RINEX version passed to the receiver converter (default `"3.04"`).
- `upload_url`: Optional `tide_server` base URL for GNSS uploads; defaults to top-level `server`.
  Useful for relayed stations that upload GNSS files directly to the central server.
- `station_identifier`: Optional `X-Station-Identifier` for GNSS uploads; defaults to top-level `identifier`.
- `upload_token`: Optional Bearer token for GNSS uploads; defaults to top-level `token`.
- `poll_interval_sec`: Polling interval in seconds for checking the local receiver (default `300`).
- `lookback_days`: Deprecated and ignored (retained only for backward compatibility with older configs). Backfill now starts automatically from the server's latest stored date (intersected with the dates still retained on the receiver) and uploads oldest-first without a fixed 30-day cap.

## cameras

Cameras configuration.

### cameras.ftp

Ftp server running on the Raspberry Pi will be provided to the camera.

#### cameras.ftp.path

The path of the ftp server, the camera will upload the image to this path.

#### cameras.ftp.hold_days

The number of days (integer) to keep the image on the ftp server.

### cameras.list

Configuration of each camera.

#### cameras.list.camera1

**camera1** is the camera name, and the camera will create a directory with this name in the root directory of ftp,
and then all photos will be written to this directory.

##### cameras.list.camera1.snapshot | username | password

**snapshot** is the camera's snapshot url(you can get it through the onvif protocol),
**username** and **password** are the username and password required to access.

## devices

List of configuration files for different connection methods

### devices.uart | tcp | gpio

Each connection method can have multiple config files.

For direct USB/serial `Modbus RTU` deployments, prefer `devices_uart_rs485_modbus.json`.
Use `devices_tcp_rs485_modbus.json` only when the RS485 bus is behind a serial-to-TCP gateway.
Do not load both files for the same physical bus at the same time.

# devices_uart_arduino.json

This sample config file exists under [`devices.uart`](#devicesuart--tcp--gpio), so it is connected via uart.

## port | read_timeout | mode | model

These are the uart configurations. In this example it will be read in [tide_client/controller/add_uart_devices.go](../../tide_client/controller/add_uart_devices.go)

### Automatic reopen of a silent connection

A connection is reopened on I/O errors, and also when it has gone silent: after 5 consecutive
requests that received no reply at all (not a single byte), tide_client closes the serial port
(or the TCP connection), waits one second and opens it again. This recovers a USB-serial
adapter that stopped receiving and a microcontroller that hung, neither of which reports an
error on this side:

- Reopening a serial port pulses DTR. A board with an auto-reset circuit, such as an Arduino
  connected through its own USB port, is reset by that pulse. A board wired through a separate
  USB-TTL adapter without DTR is not reset.
- Any received byte counts as a sign of life. One dead sensor on a shared bus does not cause a
  reopen while the other devices on that bus still answer.
- While the connection stays silent the threshold doubles after every reopen (5, 10, 20, 40,
  then every 80 requests), so the port of an unplugged sensor is not reopened in a tight loop.

Each reopen is logged as `Reopening UART port` / `Reconnecting TCP endpoint` with the reason.

## config

According to the value of [model](#port--read_timeout--mode--model), it corresponds to the configuration of different devices.
In this example it will be read in [device/transport_arduino.go](../../tide_client/device/transport_arduino.go)

## config.sdi12 | analog

Arduino can connect multiple sdi-12 or analog devices, so it is an array.

### config.sdi12[].model

Device model connected via sdi-12

### config.sdi12[].config

Configuration that will be read by the corresponding sdi-12 device. For example: [device/sdi12_ott_pls_c.go](../../tide_client/device/sdi12_ott_pls_c.go)

A few notes:

1. device_name: The name of the device, and it should be unique under a tide gauge station
2. item_type: The type of data, that will be used for front-end display and it is repeatable.
3. item_name: The name of the data.
   Because there may be multiple same item_types (such as air temperature) under a tide gauge station,
   we need another name to distinguish them.
4. cron: The cron expression used to read the data.
   [Check the cron documentation](https://pkg.go.dev/github.com/robfig/cron/v3),
   and Seconds field is optional.[Check the code where is setting `cron.SecondOptional`](../../tide_client/global/config.go)
   When multiple SDI-12 sensors share one Arduino/serial bus, stagger their cron schedules (for example `0 */2 * * * *` and `30 */2 * * * *`) rather than firing at the same second.

### SDI-12 reliability & verification

`tide_client` serializes each sensor's full SDI-12 measurement cycle (command, wait, and `aD0!`/`aD1!` reads) under one bus lock, strips leading idle-line noise bytes, enforces strict SDI-12 numeric syntax, and retries corrupted frames automatically:

- **OTT PLS-C** (SDI-12 v1.3): uses `aCC!` with 3-character CRC-16 verification on `aD0!`/`aD1!` and retries failed frames up to 3 times.
- **OTT SE 200** (SDI-12 v1.2): uses `aC!` (no hardware CRC) and verifies `aD0!` by reading the buffered value twice, using a 3rd read as a 2-of-3 tie-breaker if a silent bit-flip is detected.

### OTT PLS-C plausibility windows

The PLS-C driver discards a reading that falls outside a fixed plausibility window and
reports that item as missing. The windows are built into the driver and are **not**
configurable per station:

| Item | Accepted range |
| --- | --- |
| `water_level` | -5 ... 100 m |
| `water_temperature` | -8 ... 40 C |
| `water_conductivity` | 0.005 ... 100 mS/cm |
| `water_salinity` | 0 ... 60 |
| `water_total_dissolved_solids` | 0 ... 60 |

The bounds are inclusive, and they are wide enough to cover every PLS-C hardware variant
(level variants range over 0...100 m water column, conductivity over 5 uS/cm...100 mS/cm).
Values outside them are logged at debug level, so set `log_level` to `debug` when
diagnosing a station that reports missing readings.


### config.analog[]

Config that will be read by analog device.

# devices_uart_rs485_modbus.json

This sample config file exists under [`devices.uart`](#devicesuart--tcp--gpio), so it is connected via a local UART
RS485 adapter.

It reuses the `uart-rs485` transport and can host multiple Modbus RTU devices on the same bus, for example
`VEGAPULS61` and `ANALOG-VOLTAGE-MODBUS`.

## config[]

Each item in `config[]` is dispatched by [`tide_client/device/transport_uart_rs485.go`](../../tide_client/device/transport_uart_rs485.go).

`ANALOG-VOLTAGE-MODBUS` reads one input register with Modbus function `0x04` from register `0`, decodes the `uint16`
payload, and publishes the result as `rain_detector_voltage`.

# devices_gpio.json

This sample config file exists under [`devices.gpio`](#devicesuart--tcp--gpio), so it is connected directly to a Linux
GPIO chip.

Top-level fields:

1. `name`: Required Linux GPIO chip name, for example `gpiochip0`.
2. `config`: Array of GPIO device definitions.

## config[]

Each item in `config[]` is dispatched by [`tide_client/controller/add_gpio_devices.go`](../../tide_client/controller/add_gpio_devices.go).

`GPIOStateDetection` publishes a binary `0/1` value using the GPIO line active state.

Example:

```json
{
  "name": "gpiochip0",
  "config": [
    {
      "model": "GPIOStateDetection",
      "config": {
        "device_name": "INP2 GPIO State",
        "pin": 21,
        "item_name": "inp2_gpio_state",
        "bias": "pull_up",
        "active_low": false,
        "report_initial_value": true
      }
    }
  ]
}
```

A few notes:

1. `item_type` defaults to `gpio_state` if omitted. Override it only when a station really needs a more specific business-facing type.
2. `active_low` flips the active-state logic. With `active_low: true`, a low physical level is reported as `1`.
3. `bias` controls the internal GPIO bias resistor. Supported values are `pull_up` (default), `pull_down`, `disabled`,
   and `as_is`.
4. `report_initial_value` defaults to `true` and sends the current state once at startup.

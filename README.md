# TideGauge

TideGauge is a monorepo for tide station data collection and central synchronization.

## Modules

- `tide_server/`: central service (API, auth, sync, PostgreSQL).
- `tide_client/`: edge collector (sensors/camera, SQLite).
- `internal/syncwire/`, `internal/upstreamauth/`: shared binary columnar wire codec/framing, HTTP Upgrade transport, and upstream JWT client helpers.
- `uart-tcp-forward/`: serial-to-TCP forwarder for field devices.
- `arduino/`: firmware and protocol notes.

## Sync

- Station sync: `tide_client -> tide_server` (`POST /sync/station`: HTTP Upgrade + `yamux`, binary columnar batches with ack, and reverse camera snapshots).
- Relay sync: `tide_server -> tide_server` (`GET /relay/config` + long-polling `GET /relay/feed` with multi-upstream/multi-downstream cursor tracking).
- On reconnect or after outages, unacknowledged rows are uploaded from the persisted sequence cursor and live readings follow on the same loop.

## Docs

- Documentation index: `docs/README.md`
- Server guide: `tide_server/README.md`
- Client guide: `tide_client/README.md`
- UART forwarder guide: `uart-tcp-forward/README.md`
- Sync protocol spec: `docs/protocols/sync-v2-protocol.md`

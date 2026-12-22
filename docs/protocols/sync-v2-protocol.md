# 站点同步与服务器中继协议说明

Purpose: document the unified SQLite/Postgres storage schema, binary columnar station sync (`POST /sync/station`), HTTP relay (`GET /relay/config` + `GET /relay/feed` + `POST /relay/backfill`), and temporary legacy v1 compatibility.

Audience: developers working on `tide_client`, `tide_server`, wire encoding, or server migration.

Related Docs: [Documentation index](../README.md), [tide_server guide](../../tide_server/README.md), [tide_client guide](../../tide_client/README.md)

---

## 一、总体架构与存储对称模型

两端（站点 SQLite 与服务端 Postgres）共用同名的四张核心表：

| 表名 | 站点 SQLite | 服务端 Postgres | 说明 |
|---|---|---|---|
| `items` | 本站 item 清单与当前状态缓存 | 站点 item 目录（含自增 `id` 与软删除 `deleted_at`） | 替代各 item 动态建表；软删除保留历史数据 |
| `item_data` | `seq, item_id, recorded_at, value NOT NULL` | `item_id, recorded_at, value NOT NULL, seq` | 纯数值与 GPIO 开关量时序数据 |
| `status_events` | `seq, item_id, changed_at, status, detail` | `seq, station_id, item_name, changed_at, status, detail` | 边沿触发的状态跳变事件；服务端同时记录站点在线/离线（`item_name=''`） |
| `sync_state` | 单行 `(client_log_id, server_log_id, acked_data_seq, acked_status_seq)` | 单行 `(log_id, config_version)` | 识别重建/回滚、驱动配置全量刷新与游标同步 |

其它关键设计点：
- **树莓派 CPU 温度作为普通 item**：`tide_client` 检测到 `vcgencmd` 后自动注册 `system / cpu_temp / rpi_cpu_temp`，走 `item_data` 持久化、补传与中继；不再使用 `rpi_status_log`。
- **采样失败与 GPIO**：`item_data.value` 不允许为 `NULL`。普通传感器从成功→失败或从失败→成功时写一条 `status_events`（连续失败只写首次）；GPIO 状态项固定为 `NoStatus`，仅写 `item_data`。
- **无跨机 `row_id`**：本地 `seq` 仅用于本段链路上传游标，服务端写入按自然键 `(item_id, recorded_at)` / `(station_id, item_name, changed_at, status)` `ON CONFLICT DO NOTHING` 去重。

---

## 二、代码组织

- `internal/syncwire`：HTTP Upgrade 辅助、`[kind:1][len:4BE][payload]` 帧封装、紧凑二进制按列编解码（站点同步 `Batch` 与中继 `RelayFeed` / `RelayBackfill` 各自独立版本校验，携带显式 `DataHasMore` / `StatusHasMore` / `HasNextCursor` 位标志）。
- `tide_client/db/store.go`：SQLite 四表初始化、`RecordRound` 单事务采样落盘、`ReadNextBatch`、`ReconcileSyncState`、`SaveAck`、`CleanOutdated`。
- `tide_client/controller/sync_client.go`：统一单循环上传（无独立补传/实时分叉、无 `ingestMu`、无本地 `pubsub`）与反向摄像头抓拍子流。
- `tide_server/syncstation/server.go`：`POST /sync/station` 接入服务、游标对账、批次入库与按需摄像头抓拍。
- `tide_server/db/ingest.go`：`db.Ingest` / `db.IngestBackfill` 统一入库函数（事务级咨询锁 `pg_advisory_xact_lock`）、`QueryRelayFeed` 与 `QueryRelayBackfill`。
- `tide_server/relay/*`：`GET /relay/config`、`GET /relay/feed`、`POST /relay/backfill` 与下游拉取器（`upstream_sync_scopes` 范围账本、支持多上游、多下游、多级中继与 404 自动回退 v1）。
- `tide_server/db/migrate.go`：`-migrate` / `-migrate-verify-only` 幂等旧表迁移工具。

---

## 三、站点同步（`POST /sync/station`，支持可选 `sync_token`）

站点连接配置的 HTTP 基址（如 `https://oceans.navi-tech.net/api`），在请求头携带 `X-Station-Identifier` 及可选 `Authorization: Bearer <token>` 发起 `POST /sync/station` HTTP Upgrade（当服务端 `stations.sync_token` 非空时在升级前校验，校验失败直接返回 `401`），在 `yamux` 会话上运行：

```
Client (tide_client)                 Server (tide_server)
  │                                    │
  │──── FrameHello (Stream 1) ────────>│  identifier, client_log_id, server_log_id,
  │                                    │  devices, cameras, gpio_items
  │<─── FrameHelloAck ─────────────────│  server_log_id, acked_data_seq, acked_status_seq
  │                                    │
  │──── FramePushBatch (≤500行) ──────>│  二进制按列数据 + 状态事件 + (data_max_seq, status_max_seq)
  │<─── FramePushAck (16B) ────────────│  服务端事务提交后确认 (acked_data_seq, acked_status_seq)
  │                                    │
  │<─── FrameCameraReq (新 yamux 流) ──│  按需请求 ONVIF 实时抓拍
  │──── FrameCameraResp ──────────────>│  返回 JPEG 或错误消息
```

- **单循环统一实时与补传**：`sync_client.go` 持续按 `sync_state` 已确认游标读取最多 500 行 `item_data` 与 `status_events`（通过 `limit+1` 精确标记 `DataHasMore` / `StatusHasMore`）并等待 16 字节 `FramePushAck`；队列清空后阻塞等待 `notify` 信号，新采样落库即唤醒发送。服务端据此在补传期间静默落盘不刷屏，状态补传结束后向浏览器下发一次 `Resync`。
- **重建与回滚自愈**：`client_log_id` 或 `server_log_id` 不一致时自动重传保留期内数据；同代服务回滚时站点游标自动 `min()` 回退；`CleanOutdated` 仅删除 `seq <= acked_*_seq` 的过期行。
- **断线检测与半开接管**：站点连上与断开均通过 `db.Ingest` 写入 `status_events`（`item_name=''`）并推送 `/ws/global`。当弱网重连的新连接到达而旧会话尚未心跳超时时，服务端主动关闭旧会话并无缝接管，避免误写 `Disconnected` 抖动。

---

## 四、服务器中继（`GET /relay/config` + `GET /relay/feed` + `POST /relay/backfill`）

下游以配置的账号登录上游 `/login` 获取 Bearer token 后，采用 **全局稳态流 + 按目标分域回补（Scoped Bootstrap）** 模型：

1. `GET /relay/config`：纯配置元数据与游标水位快照（`log_id`, `config_version`, `latest_data_seq`, `latest_status_seq`, `stations`, `device_records`, `available`），在单一 `REPEATABLE READ` 只读快照中读取并遵守 `tide.data_delay_sec` 屏障、按调用者账号权限过滤，**不携带运行时 `status` / `status_changed_at`**（严格 CQRS）。
2. `POST /relay/backfill`（按目标分域回补，配合下游 `upstream_sync_scopes` 账本）：
   - 下游在 `upstream_sync_scopes(upstream_id, station_id, item_name, status_synced, data_synced)` 中持久化该上游已同步的目标清单（`item_name=''` 代表站点级状态）。每次拉取 `/relay/config` 后与账本对账：移除已被撤销的权限行（保证日后再授权时自动重新回补），并针对缺失目标发起按索引的分页回补。
   - 服务端完全无状态，在单一 `REPEATABLE READ` 只读快照内逐目标校验权限（若命中并发撤权返回 `403`，触发下游刷新 `/relay/config` 重试）与 `data_delay_sec` 延迟屏障，并将多个小目标打包进单次二进制 `RelayBackfill` 响应（微秒级 keyset 游标）：
     - `kind="status"`：按 `(changed_at ASC, seq ASC)` 命中 `status_events_lookup_idx` 反向索引扫描；下游同步排空后在 `db.IngestBackfill` 同事务内原子标记 `status_synced=true`，全部完成后向 `/ws/global` 下发单帧 `{"type": "Resync"}`。
     - `kind="data"`：按 `recorded_at ASC` 命中主键 `item_data_pkey` 扫描（天然升序最大化列式 delta-varint 压缩）；下游在单协程主循环中每轮交错拉取 1 页历史数据与 1 次非阻塞 `GET /relay/feed?wait=0`，既补齐新授权传感器的历史读数，又绝不阻塞其他站点的实时推送。
   - **冷启动、升级与重建策略**：新下游首次接入时默认（`BackfillFromZero=false`）将初始目标预设 `data_synced=true` 跳过多年历史读数，仅通过 `/relay/backfill` 完整重建状态时间轴；存量下游升级至带 `upstream_sync_scopes` 版本时对已有站点同样只补齐状态、不重拉全库旧读数；此后任何在线/离线动态新增授权均自动补齐完整状态与历史读数；若上游 `log_id` 变化（重建），清空该上游账本并全量重建。
3. `GET /relay/feed?data_after=D&status_after=S&cfg_ver=V&wait=30&limit=1000`：稳态长轮询增量流，在单一 `REPEATABLE READ` 只读快照中读取 `sync_state`、二进制按列读数与状态事件（携带独立的 `DataHasMore` / `StatusHasMore` 标志），严格遵守权限表及上游 `tide.data_delay_sec` 延迟屏障；当响应中 `config_version` 变化时，下游立即重新拉取 `/relay/config` 并对账 `upstream_sync_scopes`。
4. **多级与冗余拓扑**：
   - 所有写入（站点推送、下游拉取、分域回补、v1 兼容接入）均经 `db.Ingest` / `db.IngestBackfill` 在事务开头获取 `pg_advisory_xact_lock`，确保 `seq` 分配顺序与提交顺序一致，并发下中继游标零漏行，且任意目标的回补扫描与稳态游标并集严格覆盖 100% 事件（含事后补传的旧时间戳事件）。
   - **历史落盘与实时推送分离（显式 Catch-up / Live 模式）**：`db.Ingest` 将新写入的历史行（`StatusEvents`，用于唤醒下游中继 `feedNotifier` 与区间统计）与实际单调推进了 `stations`/`items` 当前状态的终态（`AppliedStatuses`，每个 `(station_id, item_name)` 至多一条）分离。数据与状态补传或分域回补期间静默落盘不触发实时 WebSocket 推送；一旦状态追平或状态分域回补完成，立即向 `/ws/global` 广播单帧 `{"type": "Resync"}` 触发前端全量静默对账，随后实时状态与读数即刻恢复逐条推送。
   - 多台下游各自保存自己的 `data_cursor` / `status_cursor` 与 `upstream_sync_scopes`，互不干扰；两台上游或互为上游时靠自然主键幂等去重与 `stations.upstream=false` 本地站保护防环。
5. **平滑过渡**：升级期间若下游连接尚未升级的旧上游，`GET /relay/config` 返回 `404` 时会自动回退到旧 v1 `/sync`；服务端亦暂时保留旧 v1 站点接入（`tide.listen`）与 `POST /sync`，并将数据统一写入新表。

---

## 五、GNSS HTTP 文件同步（`GET /sync/gnss/manifest` + `PUT /sync/gnss/file`）

用于替代接收机直连公网 SFTP Push，独立于 `POST /sync/station` 的 `yamux` 长连接（避免大文件补传抢占实时传感器带宽）。共享常量与校验逻辑位于 `internal/gnsssync/`：

- **认证与目录映射**：由 `tide_server` 的 `tide.gnss` 配置启用（`storage` 非空即开启）。调用方携带 `X-Station-Identifier` 与 `Authorization: Bearer <token>`；`tide.gnss.stations.<id>` 指定落盘子目录 `dir` 及可选独立 `token`（`token` 留空时回退到 Postgres 本地站点的 `sync_token`；两端均为空时默认拒绝 `401`）。
- **对账清单（`GET /sync/gnss/manifest`）**：服务端扫描 `<storage>/<dir>/RefData.<YY>/Month.<Mon>/Day.<DD>/` 下已落盘的正式文件（忽略隐藏 `.*.tmp`），返回 `{"files": {"YYYY-MM-DD/<name>": <size>}}`。不传 `from`/`to` 时进入尾部对账模式，自动定位本站最新已落盘日期并返回 `latest_date` 与尾部 2 天（`[latest_date-1, latest_date]`）文件清单（空站返回空 `latest_date` 与空 `files`）；显式传入 `?from=YYYY-MM-DD&to=YYYY-MM-DD` 时返回指定区间清单。
- **原子上传（`PUT /sync/gnss/file?date=YYYY-MM-DD&name=<filename>`）**：要求提供精确 `Content-Length`（受 `tide.gnss.max_file_mb` 限制，默认 `32 MiB`，独立于全局 1 MiB 请求体中间件；若经反向代理如 Nginx，需同步将 `client_max_body_size` 调至不小于该值）和 `X-Content-SHA256`。服务端流式写入同目录隐藏临时文件（`0644`），校验字节数、SHA-256 及 `.zip` 完整性/CRC32 后执行 `fsync` + `rename` + 目录 `fsync`，启动与每小时自动清理超时孤儿 `.tmp`。
- **客户端侧（`tide_client/gnss`）**：单并发按日期/小时从旧往新串行从 Trimble 接收机 `/xml/dynamic/fileManager.xml?listDirectory=...` 与 `/download/...` 拉入内存校验（校验 `.T04` 字节数匹配 XML `<size>` 防 `TRMB/1.2` 静默截断，忽略未封口 `.T0C`，检测 `<fScanInProg>1</fScanInProg>` 自动退避）后直推服务端，树莓派本地 0 写盘。开机或异常恢复时先探测本地接收机可达，再拉取一次尾部 `manifest` 取得服务端 `latest_date`，并与接收机实际现存日期目录取交集补传——无论断网几天、几个月还是超过接收机本地保留期，都自动从断点或接收机最早留存日期起按时间顺序补齐，跳过已被接收机循环覆盖的日期，不再受固定 30 天窗口限制。追平后的日常轮询取消定时全量对账，仅查本地接收机最近 2 天及失败待重试日期：无新文件时 0 次公网请求，新小时文件直接上传；单文件偶发失败记入待重试队列，不阻塞后续小时上传并在后续轮询或恢复对账中自动补齐。

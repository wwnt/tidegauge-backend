# 站点同步与服务器中继协议说明

Purpose: document the unified SQLite/Postgres storage schema, binary columnar station sync (`POST /sync/station`), HTTP relay (`GET /relay/config` + `GET /relay/feed`), and temporary legacy v1 compatibility.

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

- `internal/syncwire`：HTTP Upgrade 辅助、`[kind:1][len:4BE][payload]` 帧封装、紧凑二进制按列编解码（codec v2，携带独立的 `DataHasMore` / `StatusHasMore` 位标志以显式区分补传与实时）。
- `tide_client/db/store.go`：SQLite 四表初始化、`RecordRound` 单事务采样落盘、`ReadNextBatch`、`ReconcileSyncState`、`SaveAck`、`CleanOutdated`。
- `tide_client/controller/sync_client.go`：统一单循环上传（无独立补传/实时分叉、无 `ingestMu`、无本地 `pubsub`）与反向摄像头抓拍子流。
- `tide_server/syncstation/server.go`：`POST /sync/station` 接入服务、游标对账、批次入库与按需摄像头抓拍。
- `tide_server/db/ingest.go`：`db.Ingest` 统一入库函数（事务级咨询锁 `pg_advisory_xact_lock`）与 `QueryRelayFeed`。
- `tide_server/relay/*`：`GET /relay/config`、`GET /relay/feed` 与下游拉取器（支持多上游、多下游、多级中继与 404 自动回退 v1）。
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

## 四、服务器中继（`GET /relay/config` + `GET /relay/feed`）

下游以配置的账号登录上游 `/login` 获取 Bearer token 后，执行：

1. `GET /relay/config`：纯配置元数据与游标水位快照（`log_id`, `config_version`, `latest_data_seq`, `latest_status_seq`, `stations`, `device_records`, `available`），按调用者账号权限过滤，**不携带运行时 `status` / `status_changed_at`**（严格 CQRS）。新下游首次接入时 `data_cursor` 默认跳过历史（从 `latest_data_seq` 起），`status_cursor` 固定从 `0` 起由 `/relay/feed` 完整重建当前状态与状态时间轴；若上游 `log_id` 变化（重建）则双游标归零重拉。
2. `GET /relay/feed?data_after=D&status_after=S&cfg_ver=V&wait=30&limit=1000`：长轮询获取自游标以来的增量二进制按列读数与状态事件（携带独立的 `DataHasMore` / `StatusHasMore` 标志），严格遵守权限表及上游 `tide.data_delay_sec` 延迟屏障；当响应中 `config_version` 变化时，下游立即重新拉取 `/relay/config`。
3. **多级与冗余拓扑**：
   - 所有写入（站点推送、下游拉取、v1 兼容接入）均经 `db.Ingest` 在事务开头获取 `pg_advisory_xact_lock`，确保 `seq` 分配顺序与提交顺序一致，并发下中继游标零漏行。
   - **历史落盘与实时推送分离（显式 Catch-up / Live 模式）**：`db.Ingest` 将新写入的历史行（`StatusEvents`，用于唤醒下游中继 `feedNotifier` 与区间统计）与实际单调推进了 `stations`/`items` 当前状态的终态（`AppliedStatuses`，每个 `(station_id, item_name)` 至多一条）分离。数据与状态补传期间（`cursor < latest_seq` 或 `DataHasMore` / `StatusHasMore` 为真）静默落盘不触发实时 WebSocket 推送；一旦 `StatusHasMore` 归零（状态追平，无需等待海量历史数据追平），立即向 `/ws/global` 广播单帧 `{"type": "Resync"}` 触发前端全量静默对账，随后实时状态与读数即刻恢复逐条推送。
   - 多台下游各自保存自己的 `data_cursor` / `status_cursor`，互不干扰；两台上游或互为上游时靠自然主键幂等去重与 `stations.upstream=false` 本地站保护防环。
4. **平滑过渡**：升级期间若下游连接尚未升级的旧上游，`GET /relay/config` 返回 `404` 时会自动回退到旧 v1 `/sync`；服务端亦暂时保留旧 v1 站点接入（`tide.listen`）与 `POST /sync`，并将数据统一写入新表。

---

## 五、GNSS HTTP 文件同步（`GET /sync/gnss/manifest` + `PUT /sync/gnss/file`）

用于替代接收机直连公网 SFTP Push，独立于 `POST /sync/station` 的 `yamux` 长连接（避免大文件补传抢占实时传感器带宽）。共享常量与校验逻辑位于 `internal/gnsssync/`：

- **认证与目录映射**：由 `tide_server` 的 `tide.gnss` 配置启用（`storage` 非空即开启）。调用方携带 `X-Station-Identifier` 与 `Authorization: Bearer <token>`；`tide.gnss.stations.<id>` 指定落盘子目录 `dir` 及可选独立 `token`（`token` 留空时回退到 Postgres 本地站点的 `sync_token`；两端均为空时默认拒绝 `401`）。
- **对账清单（`GET /sync/gnss/manifest?from=YYYY-MM-DD&to=YYYY-MM-DD`）**：服务端扫描 `<storage>/<dir>/RefData.<YY>/Month.<Mon>/Day.<DD>/` 下已落盘的正式文件（忽略隐藏 `.*.tmp`），返回 `{"files": {"YYYY-MM-DD/<name>": <size>}}`。客户端以服务端真实文件为唯一真相源，重启、断电或换卡后直接对账补齐，且自动覆盖修复旧 SFTP 遗留的截断文件。
- **原子上传（`PUT /sync/gnss/file?date=YYYY-MM-DD&name=<filename>`）**：要求提供精确 `Content-Length`（受 `tide.gnss.max_file_mb` 限制，默认 `32 MiB`，独立于全局 1 MiB 请求体中间件；若经反向代理如 Nginx，需同步将 `client_max_body_size` 调至不小于该值）和 `X-Content-SHA256`。服务端流式写入同目录隐藏临时文件（`0644`），校验字节数、SHA-256 及 `.zip` 完整性/CRC32 后执行 `fsync` + `rename` + 目录 `fsync`，启动与每小时自动清理超时孤儿 `.tmp`。
- **客户端侧（`tide_client/gnss`）**：单并发串行从 Trimble 接收机 `/xml/dynamic/fileManager.xml?listDirectory=...` 与 `/download/...` 拉入内存校验（校验 `.T04` 字节数匹配 XML `<size>` 防 `TRMB/1.2` 静默截断，忽略未封口 `.T0C`，检测 `<fScanInProg>1</fScanInProg>` 自动退避）后直推服务端，树莓派本地 0 写盘。

# 健康状态与指标

`gramdav serve` 在 `[http] listen` 的地址上，除了 WebDAV 端点 `/dav/` 之外，还提供两个不需要登录的接口：

- `/healthz`：给人和容器的健康检查看的纯文本摘要。
- `/metrics`：Prometheus 文本格式的指标。

两者都只应在本机或内网访问。反向代理只转发 `/dav/`，不要把它们暴露到公网，见 [deploy.md](deploy.md) 的“TLS 与反向代理”。

## /healthz

只要数据库能连上就返回 200，否则返回 503（正文 `database unavailable`）。没有可用的 Worker、备份失败、有受损文件时仍然返回 200，但会写在正文里，由监控按指标告警。Docker 镜像的 `HEALTHCHECK` 和部署文档里的检查命令都用它。

正文示例：

```
ok
database: ok
workers connected: 1
worker w2 disabled since 2026-12-04T18:26:59Z: session revoked (SESSION_REVOKED)
backup: last at 2026-12-04T12:00:00Z (gramdav-20261204T120000Z.dump), next at 2026-12-04T18:00:00Z
damaged files: 0
```

- `database: ok`：数据库可用。
- `workers connected: N`：已连接 Telegram、正在使用的 Worker 数。之后每个被停用的 Worker 一行，写明停用时间和原因。
- `backup: ...`：最近一次备份、下次备份的时间；备份失败时是 `backup: FAILED at ...` 加原因；`[backup] enabled = false` 关闭备份时是 `backup: off`。
- `damaged files: N`：受损文件数。

## /metrics

每次抓取时现算：数据库里的数据（Worker、存储频道、受损文件、进行中的上传）每次查询一次，其余来自运行中的进程。计数器（`_total`）从 `serve` 启动时从 0 开始，重启后归零，Prometheus 的 `rate()` 和 `increase()` 会自动处理。

数据库连不上时 `/metrics` 返回 503，Prometheus 记为抓取失败（`up == 0`）。

### 指标一览

标签 `worker` 是 Worker 名，`channel` 是存储频道的标题（`gramdav channel list` 的 TITLE）。所有 Worker 都会列出，包括被停用的。

| 指标 | 类型 | 标签 | 含义 |
|---|---|---|---|
| `gramdav_workers_connected` | gauge | | 已连接 Telegram、正在使用的 Worker 数 |
| `gramdav_worker_state` | gauge | `worker`、`state` | Worker 当前状态为 1，其余为 0。`state` 取 `connected`（在用）、`disconnected`（未停用但连不上 Telegram，每次刷新 Worker 时重试，默认每 10 分钟）、`disabled`（授权丢失，例如被封或会话被吊销，需要重新 `gramdav worker login`） |
| `gramdav_worker_uploaded_today_bytes` | gauge | `worker` | 今天（按 `worker.daily_cap_timezone`）已上传的字节数，与每日上限的口径相同：含加密开销，一个切片上传完才计入 |
| `gramdav_worker_daily_cap_bytes` | gauge | `worker` | 该 Worker 的每日上限（`worker.daily_cap`） |
| `gramdav_worker_uploaded_bytes_total` | counter | `worker` | Telegram 接受的上传分段字节数。`rate()` 即上传速度 |
| `gramdav_worker_downloaded_bytes_total` | counter | `worker` | Telegram 返回给块请求的字节数，包括重发的请求。`rate()` 即下载速度 |
| `gramdav_worker_flood_waits_total` | counter | `worker`、`kind` | 限流次数。`kind` 是 `FLOOD_WAIT` 或 `FLOOD_PREMIUM_WAIT`（非 Premium 的 Worker 被限速）。同时在途的多个请求一起收到的限流只算一次 |
| `gramdav_worker_flood_wait_seconds` | gauge | `worker` | 该 Worker 还要等待的秒数，期间不分配任何任务；不在等待时为 0 |
| `gramdav_worker_uploading_slices` | gauge | `worker` | 正在上传的切片数（不超过 `concurrent_uploads`） |
| `gramdav_worker_read_streams` | gauge | `worker` | 正在服务的读取流数（不超过 `read_streams`） |
| `gramdav_uploads_in_progress` | gauge | `kind` | 进行中的上传数。`kind` 是 `chunked`（大文件的分块上传）或 `plain`（小文件的普通 PUT） |
| `gramdav_spool_bytes` | gauge | | 暂存（`upload.spool_dir`）中的字节数：已收到、还没被 Telegram 确认的上传数据（分块上传和普通 PUT），按存储大小计（开启加密时是加密后的分段） |
| `gramdav_read_block_seconds` | histogram | | 读取时取一个 1 MiB 块的耗时：从第一次请求到第一个应答，包括重发。桶的上界为 0.1、0.25、0.5、1、2、3、5、10、20、30、60 秒 |
| `gramdav_read_block_resends_total` | counter | | 因超过 `read.resend_after` 没有应答而重发的块请求数 |
| `gramdav_read_block_switches_total` | counter | | 因 Worker 被限流而换一个 Worker 重发的块请求数 |
| `gramdav_read_block_failures_total` | counter | | 没能取到的块数（切片丢失、Telegram 报错、所有 Worker 都要等太久），对应的读取失败 |
| `gramdav_channel_messages` | gauge | `channel` | 存储频道里 gramDAV 记录的切片消息数，包括保留期内的旧内容。达到 `channels.max_messages` 后不再写入 |
| `gramdav_channel_used_bytes` | gauge | `channel` | 这些消息存放的文件字节数（不含加密开销），包括保留期内的旧内容 |
| `gramdav_channel_writable` | gauge | `channel` | 频道还接收新文件为 1：创建者没被停用，消息数也没到上限 |
| `gramdav_damaged_files` | gauge | | 受损文件数（`gramdav damaged` 列出它们） |
| `gramdav_integrity_last_check_timestamp_seconds` | gauge | | 最近一次完整性检查结束的时间（Unix 时间）；还没检查过为 0 |
| `gramdav_integrity_last_check_unchecked_messages` | gauge | | 最近一次完整性检查中，因为没有 Worker 能读对应频道而没查到的消息数 |
| `gramdav_backup_enabled` | gauge | | 备份开启为 1，`[backup] enabled = false` 关闭时为 0 |
| `gramdav_backup_failing` | gauge | | 最近一次备份失败为 1；一个 `backup.interval` 后重试 |
| `gramdav_backup_last_success_timestamp_seconds` | gauge | | 备份目录里最新一份备份的开始时间（Unix 时间）；没有备份为 0 |
| `gramdav_backup_last_failure_timestamp_seconds` | gauge | | `serve` 启动以来最近一次备份失败的时间；没有失败过为 0 |
| `gramdav_backup_next_timestamp_seconds` | gauge | | 下一次备份的时间；备份关闭时为 0 |

### 常用查询

```promql
# 每个 Worker 的上传、下载速度（字节/秒）
rate(gramdav_worker_uploaded_bytes_total[5m])
rate(gramdav_worker_downloaded_bytes_total[5m])

# 今日上传量占每日上限的比例
gramdav_worker_uploaded_today_bytes / gramdav_worker_daily_cap_bytes

# 块读取耗时的 p50 和 p90
histogram_quantile(0.5, rate(gramdav_read_block_seconds_bucket[10m]))
histogram_quantile(0.9, rate(gramdav_read_block_seconds_bucket[10m]))

# 每个块平均重发几次
rate(gramdav_read_block_resends_total[10m]) / rate(gramdav_read_block_seconds_count[10m])
```

### Prometheus 配置示例

```yaml
scrape_configs:
  - job_name: gramdav
    static_configs:
      - targets: ["127.0.0.1:8080"]
```

告警规则示例，阈值按自己的情况调整：

```yaml
groups:
  - name: gramdav
    rules:
      - alert: GramdavDown
        expr: up{job="gramdav"} == 0
        for: 5m
      - alert: GramdavWorkerDisabled
        expr: gramdav_worker_state{state="disabled"} == 1
      - alert: GramdavWorkerDisconnected
        expr: gramdav_worker_state{state="disconnected"} == 1
        for: 30m
      - alert: GramdavNoWorker
        expr: gramdav_workers_connected == 0
        for: 10m
      - alert: GramdavBackupFailing
        expr: gramdav_backup_failing == 1 or gramdav_backup_enabled == 0
      - alert: GramdavBackupTooOld
        expr: gramdav_backup_enabled == 1 and time() - gramdav_backup_last_success_timestamp_seconds > 13 * 3600
      - alert: GramdavDamagedFiles
        expr: gramdav_damaged_files > 0
      - alert: GramdavIntegrityCheckIncomplete
        expr: gramdav_integrity_last_check_unchecked_messages > 0
      - alert: GramdavFreeWorkerThrottled
        expr: increase(gramdav_worker_flood_waits_total{kind="FLOOD_PREMIUM_WAIT"}[1h]) > 0
      - alert: GramdavNoWritableChannel
        expr: sum(gramdav_channel_writable) == 0
      - alert: GramdavSlowReads
        expr: histogram_quantile(0.9, rate(gramdav_read_block_seconds_bucket[10m])) > 3
        for: 30m
```

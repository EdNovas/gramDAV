# 11 指标、部署产物与部署文档

Status: resolved
Blocked by: 07, 08, 09, 10

## 目标

管理员能在裸 Linux（systemd）或 Docker 上部署 gramDAV，照文档配置 rclone 和 mergerfs，并通过指标监控运行状态。

## 范围

### 指标接口

使用 Prometheus 文本格式，包括：

- 每个 Worker 的状态
- 今日上传量和每日上限
- 上传速度和下载速度
- 限流次数和剩余等待时间
- 进行中的上传数和暂存占用
- 读取请求的延迟和重发次数
- 受损文件数
- 最近一次备份的时间和结果
- 每个存储频道的消息数和已用字节

### 健康接口

汇总数据库状态、可用 Worker 数和备份状态。

### 部署产物

systemd 单元文件和 Dockerfile，两者使用同一个二进制。

### 部署文档

必须包含 spec“部署文档必须包含”中的各项：

- **rclone 配置**：`vendor = nextcloud`，`nextcloud_chunk_size = 64M`，`--transfers` 不超过 Worker 数。
- **rclone 挂载**：使用 `--vfs-cache-mode full`。
- **mergerfs**：
  - gramDAV 分支设为 NC，新文件先写到本地盘，再从本地分支运行 `rclone move`。
  - `rclone move` 之后刷新挂载的目录缓存。

文档还要写明：

- **TLS**：由反向代理负责。
- **备份**：主密钥另存离线副本；元数据备份放在另一块物理盘；恢复步骤（引用 10）。
- **Worker 与频道**：登录 Worker、建存储频道、新增 Worker 的步骤。
- **不支持服务端复制**：在 gramDAV 内部用 rclone 复制（如 `rclone copy gramdav:a gramdav:b`）会失败；通过挂载复制不受影响。
- **已知风险**：
  - 免费账号会被限速。
  - 换 Worker 和多 Worker 读取都可能被 Telegram 认定为滥用。

## 验收

- [ ] 指标接口暴露上述全部指标，在模拟场景下数值正确。
- [ ] Docker 镜像能启动，连上测试数据库后通过健康检查。
- [ ] systemd 单元通过 `systemd-analyze verify`。
- [ ] 部署文档覆盖上面列出的每一项。

## 参考

- spec：部署与管理、部署文档必须包含
- `prototype-results.md`

## Comments

**实现（分支 `worktree-agent-a84099777fdff3f1c`）**

- `/metrics`（`internal/metrics`）：手写 Prometheus 文本格式 0.0.4，不加依赖。每次抓取现算：数据库部分（Worker、频道、受损文件、进行中的上传、最近一次完整性检查）每次查询，其余来自调度器、Worker 管理器、备份调度器和读取钩子。共 27 个指标，覆盖范围里的每一项，名字、类型和含义见 `docs/metrics.md`；e2e 测试保证文档与实际输出的指标和类型一致。数据库连不上时 `/metrics` 和 `/healthz` 都返回 503。
- 流量：每个 Worker 的 `telegram.Client` 在连接时包一层计数（`internal/worker/traffic.go`），记 Telegram 接受的上传分段和返回的下载字节。
- 限流：`Scheduler.FloodWait` 改为接收 `*telegram.FloodWaitError`，按 `FLOOD_WAIT` / `FLOOD_PREMIUM_WAIT` 分别计数；Worker 已在等待时收到的限流不再计数，所以同时在途的多个请求只算一次。
- `/healthz`：第一行仍是 `ok`，之后 `database: ok`、`workers connected: N`、每个被停用的 Worker 一行、备份状态、`damaged files: N`。
- 部署产物：根目录 `Dockerfile`（多阶段、BuildKit 交叉编译、`--target binary` 可单独导出二进制；运行镜像 debian trixie-slim，带 PGDG 的 `postgresql-client-${PG_MAJOR}`，默认 17；uid 10001；`HEALTHCHECK` 用 curl 请求 `/healthz`）、`.dockerignore`、`deploy/docker/compose.yaml`（服务 `gramdav` 和 `db`，备份盘挂到 `/backups`，端口只发布在 127.0.0.1）和配套的 `deploy/docker/gramdav.toml`、`deploy/gramdav.service`（系统用户 `gramdav`，`ProtectSystem=strict` 等加固，`StateDirectory=gramdav`，备份目录在 `ReadWritePaths`）。
- 文档：`docs/deploy.md`（裸 Linux 与 Docker 部署、Worker 与频道、访问凭据、TLS 与反向代理含 Caddy/nginx 例子、rclone 远端与挂载、mergerfs、`rclone move` 与 `vfs/refresh`、不支持 COPY、备份与“找回删除的文件”、监控、升级、已知风险）、`docs/metrics.md`。`docs/restore.md` 的 Docker 一节改用 Compose 的真实服务名和挂载路径，开头写明它与 `gramdav restore`（保留期内找回文件）的区别。
- 静态检查（`deploy/deploy_test.go`）：单元文件的必需键；单元的可写路径覆盖示例配置里的主密钥、暂存和备份目录；Dockerfile 与 `docs/deploy.md` 的 `go build` 参数一致（同一个二进制）；HEALTHCHECK 端口与 EXPOSE、Compose 发布端口和容器内配置一致；Compose 的数据库 URL 指向 `db` 服务；`docs/restore.md` 用的是 Compose 的服务名和挂载；`docs/deploy.md` 包含范围里列出的每一项。

**与 issue / spec 的出入**

- 上传和下载速度以字节计数器（`gramdav_worker_uploaded_bytes_total`、`_downloaded_bytes_total`）给出，速度用 `rate()` 算，而不是直接给“当前速度”。
- “读取请求的延迟”是每个 1 MiB 块从第一次请求到第一个应答的耗时直方图（含重发），不是整个 HTTP 请求的耗时；另有换 Worker 次数和失败块数。
- 今日上传量与每日上限口径相同：切片上传完才计入，含加密开销。频道已用字节是明文字节，包括保留期内的旧内容。
- 额外提供了每个 Worker 正在上传的切片数和读取流数、频道是否可写、最近一次完整性检查的时间和未查到的消息数、下次备份时间。
- `/metrics` 与 WebDAV 同一个监听地址、不需要登录；文档要求反向代理只转发 `/dav/`。
- `/healthz` 多了一行 `database: ok`。

**无法在此验证**（本机 macOS，没有 Docker 和 systemd）

- Docker 镜像能构建、启动并通过健康检查：没有构建过，PGDG 源的安装步骤和 `postgresql-client-17` 包名也只按文档写。管理员验证：在 `deploy/docker` 按 `docs/deploy.md` 准备 `.env`、`gramdav.toml` 和目录后 `docker compose build && docker compose run --rm gramdav init && docker compose up -d`，`docker compose ps` 中 gramdav 约一分钟内为 `healthy`，`curl -s http://127.0.0.1:8080/healthz` 第一行是 `ok`；`docker compose stop db` 后变为 `unhealthy`；`docker compose run --rm --entrypoint pg_dump gramdav --version` 主版本为 17。
- `systemd-analyze verify`：没有运行。管理员验证：把二进制装到 `/usr/local/bin/gramdav`、单元装到 `/etc/systemd/system/gramdav.service` 后运行 `sudo systemd-analyze verify /etc/systemd/system/gramdav.service`（应无输出），可再看 `systemd-analyze security gramdav`。单元的加固项（如 `MemoryDenyWriteExecute`、`RestrictAddressFamilies`）没有在真实 systemd 下跑过 `serve`；若启动失败，看 `journalctl -u gramdav`。
- 两者用同一个二进制：只验证了 Dockerfile 与文档的构建命令一致，以及本机 `CGO_ENABLED=0 GOOS=linux GOARCH=amd64|arm64` 都能构建出静态 ELF。
- 文档里的 rclone 挂载、mergerfs（NC 分支、`category.create=ff`）、`rclone rc vfs/refresh`、Caddy/nginx 配置和 systemd 定时器都没有实际运行，只按各自文档编写；rclone 远端配置的 `vendor = nextcloud`、`nextcloud_chunk_size = 64M` 与 e2e 测试用的相同（测试写作 `64Mi`，rclone 里两者都是 64 MiB）。
- 指标在模拟 Telegram 下验证；真实 Telegram 下的流量计数、`FLOOD_PREMIUM_WAIT` 计数留给 13。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

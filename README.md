# gramDAV

gramDAV 把文件内容存进 Telegram 私有频道，并通过 WebDAV 提供给未经修改的 rclone。它由单一管理员在一台 Linux 机器上自用，通常和本地盘、其他网盘一起由 mergerfs 合并成一个目录，供播放器等应用使用。切片、放置、调度和加密都在 gramDAV 内完成，rclone 不感知。

主要用途是影音库：大文件、读多写少、需要拖动播放，同时兼顾冷备份。设计规模为 10–100 TB、百万以内文件、单文件最大 100 GB（假设值，未实测）。它不针对大量小文件和频繁改写做优化。

> [!WARNING]
> - gramDAV 不是备份，不要让它成为不可再生数据的唯一存放处。
> - 用多个 Telegram 账号分摊限流可能被 Telegram 认定为滥用，Worker 账号可能因此被限制或封禁。只用自己持有的非主号做 Worker。详见[已知风险](docs/deploy.md#已知风险)。
> - v1 的自动测试使用模拟的 Telegram；在真实 Telegram 上的冒烟测试（ticket 13）还没有做。

## 工作方式

```
应用（播放器、下载器……）
  └─ mergerfs 合并目录
       ├─ 本地盘分支：新文件先写到这里，定时 rclone move 上传
       └─ rclone 挂载分支
             └─ rclone ─ HTTPS ─ 反向代理（TLS）─ HTTP ─ gramDAV ─┬─ PostgreSQL（元数据）
                                                                  └─ Telegram 存储频道（文件内容）
```

- **切片与存储频道。** 文件被切成**切片**（默认 1 GiB，上限取账号的 Telegram 限制：免费 2000 MiB，Premium 4000 MiB），每个切片是**存储频道**里的一条文档消息。消息用随机文件名，不自描述。一个文件的所有切片放在同一个频道里，新文件放进已用字节最少的可写频道。
- **Worker。** 收发切片的是 2–3 个 Telegram **用户账号**（不支持 Bot，见 ADR-0001），由管理员在命令行登录，会话加密后存进数据库。每个 Worker 建 2 个私有频道，所有 Worker 都是所有频道的管理员，任何 Worker 都能读任何切片。
- **元数据只在 PostgreSQL。** 目录树、文件由哪些切片组成、访问凭据都只存在数据库里，数据库是唯一权威（ADR-0003）。gramDAV 每 6 小时用 `pg_dump` 备份一次，保留 14 天，备份应放在另一块物理盘上。
- **上传。** rclone 按 Nextcloud 分块上传协议（ADR-0004）上传大于 `nextcloud_chunk_size`（推荐 64 MiB）的文件，更小的文件用普通 PUT。数据先写进本地**暂存**，Telegram 确认一个切片后立即删除。每个上传最多占两个切片的暂存。gramDAV 在等 Telegram 时用 423 和 503 让 rclone 退避重试。
- **调度与限流。** 每个 Worker 默认同时上传 1 个切片，每日上传上限 100 GB。Telegram 要求等待（`FLOOD_WAIT`、`FLOOD_PREMIUM_WAIT`）不超过 4 分钟时原地等待，超过就立即换另一个 Worker 从暂存重传。
- **读取。** 支持 Range 请求，按 1 MiB 块并行预读（只在内存中，不做磁盘缓存）。慢请求会重发，被限流时换 Worker 继续读。多 Worker 同时读取（`[read] multi_worker`）默认关闭。
- **加密。** 默认开启：每个文件一个文件密钥，按 64 KiB 分段加密（ADR-0006）。文件密钥和 Worker 会话由数据库之外的**主密钥**保护，务必另存一份离线副本。
- **删除与覆盖。** 被删除或覆盖的内容保留 7 天，期间可用 `gramdav restore` 找回。

术语以 [CONTEXT.md](CONTEXT.md) 为准。

## v1 不做

- 副本：数据模型允许一个切片放在多个位置，但还没有实现复制
- 服务端复制（WebDAV COPY 返回 501）
- 网页管理界面、多租户、多实例
- Bot Worker
- 从存储频道重建目录
- Finder、Windows 资源管理器直接挂载（v1 只保证 rclone）

## 快速上手

完整步骤（systemd、Docker、反向代理、rclone 挂载、mergerfs）见 [docs/deploy.md](docs/deploy.md)。下面是最小流程。

**准备：**
- Linux（amd64 或 arm64）
- PostgreSQL（测试和 Docker 部署用 17）
- Go 1.26 或更新版本
- 在 <https://my.telegram.org> 申请的 `api_id` 和 `api_hash`
- 2–3 个非主号的 Telegram 用户账号

```sh
# 构建单个静态二进制
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o gramdav ./cmd/gramdav

# 配置：至少填 [database] url、[telegram] api_id 和 api_hash、[webdav] quota、[backup] dir
cp gramdav.example.toml gramdav.toml
export GRAMDAV_CONFIG=$PWD/gramdav.toml

./gramdav init                     # 生成主密钥并建表；随后立刻保存主密钥的离线副本
./gramdav worker login acct1       # 每个 Worker 账号一次：输入手机号、验证码、两步验证密码
./gramdav worker login acct2
./gramdav channel create           # 每个 Worker 建 2 个存储频道（serve 运行时不能执行）
./gramdav credential add alice     # 新建访问凭据，只打印一次密码
./gramdav serve                    # 在 [http] listen 上提供 WebDAV，TLS 交给反向代理
```

rclone 端使用 Nextcloud 模式，`--transfers` 不要超过 Worker 数：

```sh
rclone config create gramdav webdav \
  url=https://dav.example.com/dav/files/alice \
  vendor=nextcloud user=alice pass=访问凭据的密码 \
  nextcloud_chunk_size=64M
rclone copy ./movies gramdav:movies --transfers 2
```

## 命令

每个命令都读取配置文件：先看 `-config PATH`，再看 `$GRAMDAV_CONFIG`，最后用 `/etc/gramdav/gramdav.toml`。`gramdav help` 列出全部命令。

| 命令 | 作用 |
|---|---|
| `init` | 生成主密钥文件，建立数据库表 |
| `migrate` | 执行待应用的数据库迁移（`serve` 启动时也会自动执行） |
| `serve` | 提供 WebDAV，并在后台定时备份、完整性检查和清理过了保留期的内容 |
| `credential add [-read-only] NAME` / `list` / `remove NAME` | 管理访问凭据 |
| `worker login NAME` / `list` | 登录 Worker；列出 Worker 的 DC、Premium、切片大小、上传上限和状态 |
| `channel create` / `sync` / `list` | 建存储频道；让所有 Worker 加入所有频道；列出频道。`create` 和 `sync` 要先停止 `serve` |
| `restore list [PATH]` / `restore [-to PATH] [-overwrite] ID...` | 找回保留期内被删除或覆盖的内容 |
| `backup` | 立即用 `pg_dump` 备份一次元数据 |
| `check` | 立即检查所有切片消息是否还在 |
| `damaged` | 列出受损文件（有切片丢失的文件） |

## 配置

[gramdav.example.toml](gramdav.example.toml) 是带完整说明的模板，分为以下几节：

| 节 | 内容 |
|---|---|
| `[database]` | 数据库连接 |
| `[http]` | 监听地址 |
| `[webdav]` | 配额、普通 PUT 的大小上限 |
| `[telegram]` | `api_id` 和 `api_hash` |
| `[channels]` | 单频道消息上限 |
| `[retention]` | 保留期 |
| `[encryption]` | 加密开关 |
| `[backup]` | 元数据备份 |
| `[worker]`、`[workers.NAME]` | 切片大小、并发、每日上限等，可以按 Worker 单独设置 |
| `[read]` | 预读、慢请求重发、多 Worker 读取 |
| `[integrity]` | 完整性检查周期 |
| `[upload]` | 暂存目录、重复 MOVE 的有效时间、闲置超时 |

## 监控

`serve` 在同一个地址上还提供两个不需要登录的接口，只应在本机或内网访问：

- `/healthz`：纯文本摘要，列出数据库、Worker、备份和受损文件的状态。
- `/metrics`：Prometheus 格式的指标。

指标列表和告警示例见 [docs/metrics.md](docs/metrics.md)。

## 开发与测试

```sh
export GRAMDAV_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable'
export GRAMDAV_TEST_RCLONE=$(command -v rclone)
go test ./...
```

- 自动测试使用模拟的 Telegram（`internal/telegram/fake`）、真实的 PostgreSQL 和真实的 rclone。
- 测试会在 `GRAMDAV_TEST_DATABASE_URL` 指向的服务器上为每个测试新建数据库，用完删除。
- 没有设置这两个环境变量时，需要它们的测试会被跳过。
- `pg_dump`、`pg_restore` 不在 `PATH` 里时，用 `GRAMDAV_TEST_PG_BIN` 指定所在目录。
- 真实 Telegram 只做手动冒烟测试。

代码结构：

| 路径 | 内容 |
|---|---|
| `cmd/gramdav` | 程序入口 |
| `internal/cli`、`internal/app`、`internal/config` | 命令行、组装、配置 |
| `internal/webdav` | WebDAV 协议与 Nextcloud 分块上传 |
| `internal/content` | 上传、暂存、读取 |
| `internal/schedule`、`internal/worker` | 调度、每日上限、限流；Worker 的连接与状态 |
| `internal/telegram` | gramDAV 访问 Telegram 的唯一接口；`gotd` 是基于 gotd/td 的实现，`fake` 是测试用的模拟 |
| `internal/tree`、`internal/channel`、`internal/credential` | 目录树与文件布局、存储频道与放置、访问凭据 |
| `internal/encryption`、`internal/masterkey` | 加密格式、主密钥 |
| `internal/retention`、`internal/integrity`、`internal/backup` | 保留期清理、完整性检查、元数据备份 |
| `internal/metrics`、`internal/db` | 指标；数据库连接与迁移 |
| `internal/gramdavtest`、`internal/testenv` | 进程内测试服务器；测试用的 PostgreSQL 和 rclone |
| `e2e` | 端到端测试 |
| `deploy` | systemd 单元和 Docker Compose |

## 文档

- [docs/deploy.md](docs/deploy.md)：部署、rclone 与 mergerfs、备份、监控、升级、已知风险
- [docs/metrics.md](docs/metrics.md)：`/healthz` 与指标
- [docs/restore.md](docs/restore.md)：从元数据备份恢复数据库
- [CONTEXT.md](CONTEXT.md)：术语表
- [docs/adr/](docs/adr/)：架构决策记录
- [.scratch/gramdav-v1/spec.md](.scratch/gramdav-v1/spec.md)：v1 规格；同目录下的 `issues/` 是实现 ticket，`prototype-results.md` 是原型实测结果

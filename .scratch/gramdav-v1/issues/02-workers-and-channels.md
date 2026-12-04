# 02 Worker 登录与存储频道

Status: resolved
Blocked by: 01

## 目标

管理员能在命令行登录 Worker、建立存储频道。gramDAV 能读出每个 Worker 的上传上限，也能发现已失效的 Worker。所有 Telegram 调用都经过同一个接口，测试时换成模拟实现。

## 范围

- **Telegram 接口**：
  - 覆盖 gramDAV 需要的操作：登录、读取客户端配置、建频道、邀请成员和设管理员、上传文档、按 ID 获取消息、按偏移读取文件、删除消息。
  - 提供两个实现：基于 gotd/td 的真实实现，以及在内存中运行的模拟实现。
  - 模拟实现要能注入 `FLOOD_WAIT`、`FLOOD_PREMIUM_WAIT`、会话失效等错误，并按 Telegram 的规则校验 `upload.getFile` 的偏移和长度。后续 issue 会继续扩充它。
- **登录**：`gramdav worker login <名称>`
  - 交互式输入手机号、验证码和两步验证密码。输入不回显，也不写入磁盘。
  - 只接受用户账号（ADR-0001）。
  - 会话用主密钥加密后存入 PostgreSQL。
  - 所有 Worker 共用配置里的同一组 `api_id` 和 `api_hash`。
- **上限**：
  - 每个 Worker 记录所在 DC、是否 Premium，以及 Telegram 上限（`upload_max_fileparts_*` × 512 KiB）。启动时读取，之后定期刷新。
  - 切片大小按 Worker 配置，默认 1 GiB。配置值超过上限时按上限使用，并告警。
- **查看**：`gramdav worker list` 显示每个 Worker 的名称、DC、是否 Premium、切片大小和上限、状态。
- **存储频道**：
  - `gramdav channel create`：每个启用的 Worker 各建 2 个私有频道。
  - `gramdav channel sync`：确保所有 Worker 都在所有存储频道里并担任管理员。新加 Worker 后运行。
  - 每个 Worker 保存自己对每个频道的 `access_hash`。
- **Worker 失效**：会话被吊销、账号被封等情况下，自动停用该 Worker，并在日志和健康接口中显示。它创建的存储频道标记为不可写入。

## 不在本 issue

- 上传和读取内容：03。
- 调度和限流处理：06。
- 指标接口：11。
- 用真实 Telegram 账号登录：13，由管理员手动完成。

## 验收

- [ ] 用模拟 Telegram 的自动测试覆盖登录、建频道、同步管理员。
- [ ] 数据库里的会话是密文；换一个主密钥文件后无法解密，`serve` 报错退出。
- [ ] 模拟 Premium 状态变化后，刷新得到的上限和切片大小随之改变。
- [ ] 模拟会话失效后，该 Worker 被停用、它的频道不可写入，`worker list` 显示原因。

## 参考

- spec：Worker、切片大小、存储频道
- ADR-0001；ADR-0006（主密钥也保护会话）
- `prototype/tgspike`：一次性代码，展示了 gotd 的登录、建频道、设管理员和读取上限
- `prototype-results.md`：账号上限、`file_reference` 过期等实测结果

## Comments

**实现（分支 `worktree-agent-a9272f6b8cd9b4348`）**

- Telegram 接口在 `internal/telegram`：`Network.Connect` 返回 `Client`，方法与 Telegram 请求一一对应（登录、`Self`、建频道、导出邀请、入群、设管理员、`SaveFilePart`、`SendDocument`、`GetMessages`、`GetFile`、`DeleteMessages`）。限流以 `*FloodWaitError{Duration, Premium}` 返回，授权失效以 `*AuthLostError` 返回并回调 `ConnectOptions.OnAuthLost`，`file_reference` 过期为 `ErrFileReferenceExpired`，接口层不做任何等待或重试。`telegram.Upload` 把流按 512 KiB 分段上传后发成文档消息，限流交给调用方的 `OnFloodWait` 决定（原地等或换 Worker，供 06 使用）。
- 模拟实现 `internal/telegram/fake`：按账号区分的 `access_hash` 和 `file_reference`、分段与段数上限、`upload.getFile` 的对齐规则、每次最多 100 个消息 ID；可注入任意错误或延迟（`Intercept`）、吊销会话、封号、切换 Premium、缩小段数上限、让 `file_reference` 过期、删除消息。
- 真实实现 `internal/telegram/gotd`：gotd 的薄封装，只用原始 RPC，不用会自行等待限流的 uploader/downloader。
- `gramdav worker login|list`、`gramdav channel create|sync|list`。会话用主密钥 AES-256-GCM 加密后存入 `workers.session`；`serve` 启动时任一启用的 Worker 会话无法解密即报错退出。`serve` 启动时读取上限，之后每 10 分钟刷新一次，同时接入新登录的 Worker。授权失效时 Worker 立即停用并记录原因，它创建的频道不可写入，`worker list` 和 `/healthz` 显示原因。
- 验收各项都有自动测试（`e2e/workers_test.go`、`e2e/channels_test.go`、`internal/telegram/telegram_test.go`），使用模拟 Telegram 和真实 PostgreSQL，`go test -race ./...` 通过。

**与 issue / spec 的出入**

- `go.mod` 的 go 版本升到 1.26.0（gotd v0.167.1 要求）。
- `channel create` 只为已建频道不足 2 个的启用 Worker 补建，重复运行不会多建；建完后自动执行一次 `channel sync`。
- 切片大小在配置文件中设置：`[worker] slice_size` 为默认值，`[workers.<名称>] slice_size` 单独覆盖。刷新间隔目前只能由测试通过 `app.Options` 调整，默认 10 分钟。
- 登录时手机号也不回显（ticket 要求输入都不回显）。
- 只有频道创建者能把新 Worker 设为管理员。创建者已停用时，`channel sync` 无法让新 Worker 成为它那些频道的管理员，会报错说明原因。
- `/healthz` 在有 Worker 停用时仍返回 200，正文列出停用的 Worker 和原因；状态码如何汇总留给 11。

**无法在此验证**

- gotd 实现没有连接过真实 Telegram（13）：登录流程、建频道、邀请入群（含已在群中时的 `USER_ALREADY_PARTICIPANT` 分支）、设管理员、`Start` 与授权失效回调的实际时机、各类错误到接口错误的映射，只有错误映射和读取上限的解析有单元测试。
- 已知大小不超过 10 MiB 时用普通分段上传，大小未知时一律用大文件分段；Telegram 是否接受小于 10 MiB 的大文件分段上传没有实测。
- 命令行（`channel create/sync`）与 `serve` 在两个进程里同时使用同一会话，是否会触发 `AUTH_KEY_DUPLICATED` 没有实测。

**评审后修复（2026-12-04）**

- 同一时间只有一个进程连接 Worker：`serve` 运行期间持有 PostgreSQL 会话级咨询锁（`db.LockWorkers`、`db.LockServe`）。`channel create/sync` 在 `serve` 运行时拒绝执行，提示先停止 `serve`；第二个 `serve` 拒绝启动；`channel` 命令运行时 `serve` 也拒绝启动。上面“命令行与 serve 同时使用同一会话”的情况不再发生，部署文档的 Worker 与频道步骤已相应修改。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

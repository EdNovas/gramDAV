# 02 Worker 登录与存储频道

Status: ready-for-agent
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

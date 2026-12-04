# 07 读取：预读、慢请求重发与多 Worker 读取

Status: resolved
Blocked by: 06

## 目标

让读取支撑拖动播放：并行预读、重发慢请求、遇到限流时换 Worker，并提供可选的多 Worker 读取。

## 范围

按 spec“读取”实现。

- **连接与读取流**：
  - 每个 Worker 默认使用 8 条下载连接，同时服务最多 2 个读取流，两项都可配置。
  - 所有 Worker 都已满时，新的读取流排队等候，最多等 4 分钟，超时返回 503。
- **预读**：只做内存预读。预读窗口内同时请求多个 1 MiB 块，默认 8 个，可配置。块按顺序交付给客户端。
- **慢请求重发**：
  - 某个块请求超过 3 秒（可配置）还没完成，就在另一条连接上重发，取先到的结果。
  - 开启多 Worker 读取时，优先换到另一个 Worker 重发。
- **读取遇到限流**：
  - 立即换一个没被限流的 Worker 继续读。
  - 全部 Worker 都被限流时：
    - 最短等待不超过 4 分钟：原地等。
    - 超过 4 分钟：中断这次读取。还没发出响应头时返回 503；响应已在传输中则断开连接。
- **多 Worker 读取**：默认关闭。开启后，预读窗口里的块分给所有没被限流的 Worker。
- **取消**：客户端断开连接或跳转时，取消不再需要的请求。

## 验收

使用模拟 Telegram，可以注入延迟分布和限流。

- [ ] 模拟一成请求延迟 20 秒：顺序读取时，最长停顿接近重发阈值，而不是 20 秒。
- [ ] 读取过程中注入限流：读取换到另一个 Worker 继续，内容正确。
- [ ] 全部 Worker 都被限流且等待超过 4 分钟：
  - 还没发出响应头时返回 503。
  - 传输中则断开连接；rclone 重新发起后能读完。
- [ ] 开启多 Worker 读取时，两个 Worker 都参与同一个读取流；关闭时只有一个 Worker 参与。
- [ ] 客户端中途断开后，相关请求被取消，不再占用连接。
- [ ] 每个 Worker 同时服务的读取流不超过配置值。

## 参考

- spec：读取、限速与调度
- `prototype-results.md`：第三轮的速度、延迟分布，以及“限速主要按账号计算”的结论

## Comments

**实现（分支 `worktree-agent-a25da0c05a71cf95f`）**

- 读取流（`content/read.go`）：每个 GET 的 `Reader` 是一个读取流。它在内存中同时请求 `read_ahead` 个 1 MiB 块（默认 8），按顺序交付；客户端读走一块，窗口就往后补一块，不会请求范围之外的块。加密内容仍按分段解密，跨块的分段取两块。
- 慢请求重发：一个块超过 `resend_after`（默认 3 秒）还没回来，就再发一次，每过一个阈值再发一次，同一块最多 3 个请求同时在途；先到的结果有效，其余取消。单 Worker 时重发走同一 Worker 的另一条连接；多 Worker 时优先换另一个 Worker。
- 调度（`schedule/read.go`）：`Scheduler.Read` 换成 `ReadStream`。读取流占用 Worker 的读取流名额（`[worker] read_streams`，默认 2，可按 Worker 覆盖），优先选服务读取流最少的。全部已满时排队，最多等 `Wait`（4 分钟），然后 503（`ErrNoWorkerFree`）。
- 限流：读取收到的限流照旧报告给调度器；该 Worker 被读取流立即放掉，块马上改由另一个 Worker 请求。全部成员都被限流时，最短等待不超过原地等待上限（4 分钟）就原地等，否则读取失败：响应头发出前是 503 加 `Retry-After`，之后是断开连接。
- 多 Worker 读取（`[read] multi_worker`，默认关闭）：读取流占用所有能服务它的 Worker（不被限流、有空余名额），窗口里的块轮流分给它们。
- 下载连接（`[worker] download_connections`，默认 8，可按 Worker 覆盖）：经 `telegram.ConnectOptions.DownloadConnections` 设为 gotd 的 `FilePoolSize`。模拟 Telegram 也按此限制同时在途的 GetFile，超出的排队，和 gotd 的连接池一样。
- 取消：客户端断开（或 rclone 跳转时关掉旧请求）时，请求的 context 结束，在途的块请求全部取消，读取流名额释放。webdav 的 GET 在结束时 `Close` 读取器。
- 指标的接口（给 11）：`content.Options.OnBlockRead` 收到每个块的耗时、重发次数、因限流换 Worker 的次数和错误。app 里还没有接上。
- 验收各项都有自动测试（`e2e/read_test.go`，模拟 Telegram，真实 PostgreSQL 和 rclone v1.76.0）：
  - 每第十个块请求延迟 20 秒、重发阈值 0.5 秒：顺序读取最长停顿不超过 2 秒，内容正确。
  - 读取途中一个 Worker 收到 10 分钟限流：另一个 Worker 接着读，内容正确，被限流的 Worker 之后最多只有限流前已在途的请求（≤ 8 个）。
  - 全部 Worker 等待 10 分钟：响应头前 503 且有 `Retry-After`；传输中断开连接，已收到的字节正确。按比例缩短（原地上限 1 秒、限流 2 秒）后，rclone copy 重新发起并读完，GET 次数 ≥ 2。
  - 全部 Worker 短暂限流（1 秒，上限 2 秒）：原地等待后一次读完。
  - 多 Worker 开启时两个 Worker 都请求了同一 GET 的块，关闭时只有一个；开启时，一个 Worker 的所有请求都慢 20 秒，重发到另一个 Worker，停顿约为阈值。
  - 客户端读一部分后断开：在途的块请求全部取消，Worker 的名额释放，下一个 GET 立即成功。
  - `read_streams = 1`、`read_ahead = 1` 时，4 个并发 GET 中每个 Worker 最多 1 个块请求在途；全部 Worker 都占满时，新 GET 等待后 503。
  - `download_connections = 2` 时，每个账号最多 2 个块请求同时在途。
  - 配置的默认值、按 Worker 覆盖和非法值（`internal/config`）。

**与 issue / spec 的出入**

- 排队等读取流名额的上限沿用请求等待 `Wait`（`app.Options.ClientWait`，默认 4 分钟），不是单独的配置项。排队不保证先来先得。
- 读取中途换 Worker 时，如果其他 Worker 的名额都满了，会等名额（最多 `Wait`），而不是超出 `read_streams`。
- 多 Worker 读取的读取流在每个参与的 Worker 上都占一个名额。
- 同一块最多 3 个请求同时在途（spec 没有规定）；之后不再重发，等已发出的请求。
- 文件引用过期的重试仍是每个请求最多 3 次。并行读取下，所有在途请求会同时遇到过期，所以 `TestReadSurvivesFileReferencesExpiringMidway` 改为在读取中途让引用过期三次，而不是每三个块请求过期一次（后者在并行请求下必然会耗尽某个请求的重试次数）。
- `Scheduler.Available` 随唯一的使用者 `Scheduler.Read` 一起删除。
- 读取流在第一次需要块时才向调度器申请 Worker；GetMessages 的结果按（Worker，消息）在一个读取流内缓存，同一消息并发请求只取一次。跨请求不缓存，rclone 每次跳转都要重新 GetMessages。

**无法在此验证**

- 没有连接真实 Telegram（13）：8 条下载连接、预读 8 块、3 秒重发阈值能否达到 prototype 第三轮的 8–9 MiB/s，以及重发是否会更快触发限流，都没有实测。下载连接数与预读窗口的最佳组合需要用真实账号再测。
- gotd 的 `FilePoolSize` 是每个 DC 一个连接池；跨 DC 读取（每个 DC 各 8 条连接）没有验证。
- 真实读取中，客户端暂停播放但不断开连接时，读取流会一直占着名额；rclone 的 VFS 下载器空闲后会关闭连接，但具体时间没有测。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

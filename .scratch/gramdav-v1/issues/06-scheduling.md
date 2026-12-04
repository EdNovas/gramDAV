# 06 多 Worker 调度、每日上限与限流

Status: resolved
Blocked by: 05

## 目标

多个 Worker 分担上传并遵守每日上限。遇到限流时，按 spec 原地等待或换 Worker；Worker 失效时自动退出调度。

## 范围

按 spec“限速与调度”实现。

### 调度

- 上传每个切片时，选一个空闲、没被限流、没达到每日上限的 Worker。
- 每个 Worker 默认同时上传 1 个切片，可配置。

### 每日上限

- 默认 100 GB，可配置。是软上限：
  - 全部 Worker 都达到上限后，新的分块上传在 MKCOL 时返回 503。
  - 已经开始的上传可以超出上限。
- 普通 PUT 不受上限约束，但计入用量。
- 读取不受上限影响。
- 用量按自然日重置。时区可配置，默认 UTC。

### 上传遇到限流

`FLOOD_WAIT` 和 `FLOOD_PREMIUM_WAIT` 按同样规则处理：

- **等待不超过 4 分钟**：原地等待。
- **超过 4 分钟**：立即换一个没达到上限的 Worker，从暂存重传当前切片。如果接手的 Worker 上限较小，就把暂存中的切片按加密分段边界重新切小。
- **全部 Worker 都在等待**：分块 PUT 和 MOVE 按 05 的方式返回 503 和 423，让 rclone 重试。
- **被限流的 Worker**：在等满全部时间之前，不分配任何任务，读取也不分配（读取部分见 07）。

### Worker 失效

失效的 Worker 退出调度，它正在上传的切片换另一个 Worker 重传。

## 验收

使用模拟 Telegram，测试中可以缩短各项时间常量。

- [ ] 有两个 Worker 时，两个并发上传分别由不同的 Worker 完成。
- [ ] 全部 Worker 达到每日上限后，MKCOL 返回 503，目标路径的旧文件不受影响；普通 PUT 仍然成功，并计入用量。
- [ ] 注入 2 分钟的 `FLOOD_WAIT`：原地等待后继续上传。
- [ ] 注入 10 分钟的 `FLOOD_PREMIUM_WAIT`：立即改由另一个 Worker 从暂存重传。最终文件正确，没有重复或孤儿消息。
- [ ] 接手的 Worker 上限较小时，切片被重新切小，读取结果正确。
- [ ] 全部 Worker 都被限流、且等待时间短于 rclone 的重试总时长时，rclone 经过重试最终成功。
- [ ] 上传途中 Worker 失效，上传仍然成功。

## 参考

- spec：限速与调度
- ADR-0006：切片边界对齐加密分段
- `prototype-results.md`：免费账号限速、实测上传速度

## Comments

**实现（分支 `worktree-agent-af9d11b214049761c`）**

- 调度器（新包 `internal/schedule`）：上传按切片向调度器要一个 `Slot`。候选 Worker 必须已连接、是存储频道成员、没有被限流、正在上传的切片数低于 `concurrent_uploads`。先选没达到每日上限的，再选正在上传少的，再按名字。没有空闲的 Worker 就等待。全部达到上限时仍从超限的 Worker 中选（软上限，已开始的上传继续）。
- 限流：谁从 Telegram 收到 `FLOOD_WAIT` / `FLOOD_PREMIUM_WAIT`，谁就报告给调度器（`FloodWait`）。等待结束前，这个 Worker 拿不到新的上传切片；读取（`Read`）、保留期清理和完整性检查（`Member`）也都绕开它。不超过 4 分钟的等待原地等完：`Slot.Client()` 在每次 `SaveFilePart` / `SendDocument` 前都先等，所以同一 Worker 并行的各个 part 在等待期间都不发请求。超过 4 分钟的等待返回 `schedule.ErrFlooded`。
- 分块上传（`content/upload.go` 的 `send`）：遇到 `ErrFlooded`、或 Worker 失效、且这一段还没发出消息时，立即改由另一个 Worker 从暂存重传同一段。失效的 Worker 记入 `Skip`。暂存切片按频道成员中最大的切片大小切；接手的 Worker 切片较小时，按加密分段边界再切小（ADR-0006）。暂存是明文，重传时重新加密，字节相同。
- 普通 PUT（`content/write.go`）：每个切片也经调度器，等空闲 Worker 最多 `Wait`，超时返回 503（`ErrNoWorkerFree`）。短限流原地等待。长限流或 Worker 失效时，没有暂存可重传，PUT 返回 503，由 rclone 重传整个文件。
- 每日上限：迁移 `0006_daily_usage.sql` 新增 `worker_uploads(worker_id, day, bytes)`。计数单位是 Telegram 已接受的 part 字节（失败的切片也算），释放 Slot 时写入。启动时读回当天用量。日期按 `daily_cap_timezone` 计算，时钟可注入。全部已连接的 Worker 都达到上限后，MKCOL 返回 503（`content.ErrDailyCap`，并记 Warn 日志）；已开始的上传和普通 PUT 继续，并计入用量。
- 全部 Worker 都被限流时，分块 PUT 和 MOVE 沿用 05 的等待：最多 `Wait`，之后分别返回 503 和 423。普通 PUT 等不到 Worker 返回 503。
- 08 的保留期清理、09 的完整性检查、05 删除放弃上传的消息，都改为经 `Schedule.Member` 选 Worker：按名字取第一个未被限流的成员。它们收到的限流会报告给调度器，然后自己等完再用同一个 Worker 重试，不分散到其他 Worker。
- 配置 `[worker]`：`concurrent_uploads`（默认 1）、`daily_cap`（默认 "100 GB"）、`daily_cap_timezone`（默认 "UTC"，内嵌 tzdata）。前两项可在 `[worker.overrides.<名字>]` 中按 Worker 覆盖。原地等待的上限是 `app.Options.MaxInPlaceWait`（默认 4 分钟，测试用 `gramdavtest.WithMaxInPlaceWait` 缩短），不是配置项。
- 验收各项都有自动测试（`e2e/scheduling_test.go`），使用真实 rclone v1.76.0、真实 PostgreSQL 和模拟 Telegram：
  - 两个并发上传分别由两个 Worker 完成，每个 Worker 同时只发一个切片。
  - 上限：时区 Asia/Shanghai、时钟拨到当地午夜前。MKCOL 返回 503、旧文件不变；普通 PUT 成功并计入用量；过了午夜 MKCOL 恢复 201。
  - 短限流原地等待，期间该 Worker 不发任何请求。
  - 10 分钟的 `FLOOD_PREMIUM_WAIT` 后，另一个 Worker 立即重传；`rclone check --download` 通过，消息数等于切片数（无重复、无孤儿），被限流的 Worker 之后不再收到请求。
  - 切片较小的 Worker 接手后切成三段。
  - 全部 Worker 都被限流时，rclone 重试后成功。
  - 上传途中撤销一个 Worker 的会话，上传成功。
  - 被上传限流的 Worker 不参与清理和检查。

**与 issue / spec 的出入**

- 普通 PUT 没有暂存。遇到长限流或 Worker 失效时，返回 503 让 rclone 重传，而不是换 Worker 续传。
- 选择顺序是：未达上限 → 正在上传的切片少 → 名字。不按当天已上传字节数均衡。
- 后台任务（清理、检查、删除孤儿消息）不分散到多个 Worker，自己等完限流再重试，避免把限流扩散到读取要用的 Worker。等待期间它们报告的限流会让该 Worker 暂停接收其他任务。
- 读取：本票只做到不选被限流的 Worker，并记录读取时收到的限流。读取中途换 Worker、多 Worker 并行读取留给 07（`content/read.go` 的 TODO(07)）。
- 限流等待按真实时间计算；每日上限的日期用注入的时钟。

**无法在此验证**

- 没有连接真实 Telegram（13）：真实的限流是按方法还是按账号计算，gotd 在会话失效时何时调用 OnAuthLost，都没有验证。
- 真实账号的每日上限阈值，以及 100 GB 级别的用量，没有实测；测试用 1 MiB 的上限和很小的切片。
- 同一个 Worker 的多个 gramDAV 进程（如 `gramdav check` 与 serve 同时运行）彼此不知道对方的限流状态，`worker_uploads` 只有 serve 写入。

**评审后修复（2026-12-04）**

- 普通 PUT 也经暂存：请求体按切片写入暂存，切片由与分块上传相同的 `upload.send` 上传。长限流或 Worker 失效时改由其他 Worker 从暂存重传，不再返回 503；全部 Worker 都在等待时，等满 `Wait` 才返回 503。上面“普通 PUT 没有暂存”一条不再成立。
- 选择 Worker 的规则改为：未被限流、未达每日上限的 Worker 总是优先，它们都忙时切片等待，不再交给已超上限的 Worker；只有不存在未被限流、未达上限的 Worker 时，才用已超上限的 Worker（已开始的上传和普通 PUT 可以超出）。超过 4 分钟的限流换 Worker 时同样遵守。上面“全部达到上限时仍从超限的 Worker 中选”一条的前提由此收紧。
- `gramdav check` 在 `serve` 运行时交给 `serve` 执行，与 `serve` 共用限流状态；`channel` 命令只能在 `serve` 停止时运行（见 02、09 的评审后修复）。上面“多个进程彼此不知道对方的限流状态”一条不再成立。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

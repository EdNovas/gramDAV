# 09 完整性检查与受损文件

Status: resolved
Blocked by: 03

## 目标

找出已经无法取回的切片，标记受损文件；读取受损文件时报错。

## 范围

- **定期检查**：
  - 默认每月一次，可配置。逐一确认所有切片消息是否还在存储频道里。
  - 用 `channels.getMessages` 分批查询，每批最多 100 条。
  - 遇到限流时按规则等待，不影响前台读写。
- **标记**：
  - 消息已不存在，或消息里已经没有文档，就把这个切片标记为丢失。
  - 有任何一个切片丢失的文件，就是受损文件。v1 没有副本。
- **命令**：
  - `gramdav damaged`：列出受损文件，包括路径、大小和丢失的切片。
  - `gramdav check`：立即运行一次检查。
- **读取**：
  - 读取受损文件时返回错误，不能返回 200 加残缺数据。
  - 读取时如果发现消息已经不存在，也按切片丢失处理。
- **可见性**：受损文件数在日志和健康接口中可见。指标接口在 11。

## 验收

- [ ] 在模拟 Telegram 中删除一条切片消息后，`gramdav check` 把对应的文件标为受损，`gramdav damaged` 能列出它。
- [ ] 读取受损文件时返回错误；读取其他文件不受影响。
- [ ] 检查过程中注入限流，检查在等待之后完成。

## 参考

- spec：完整性
- ADR-0005：按文件放置，丢失一个频道只影响该频道里的文件

## Comments

**实现（分支 `worktree-agent-a3bd61193d657c4ac`）**

- 数据模型（迁移 `0009_integrity.sql`）：`slice_locations.lost_at` 记录发现该位置的消息已不存在（或没有文档）的时间，并有只含丢失行的部分索引；一个切片的所有位置都丢失时切片丢失，有丢失切片的树中文件即受损文件。`integrity_checks` 每次跑完的检查记一行（开始、结束、检查数、丢失数、未能检查数）。
- 检查（`internal/integrity`）：按频道、按消息 ID 顺序每批最多 100 条调用 `channels.getMessages`，由一个已连接的频道成员 Worker 查询；结果原样写回：不存在或没有文档的标为丢失，之前标为丢失但这次查到的取消标记。检查覆盖所有切片消息，包括已删除、尚在保留期内、可以 `restore` 的内容；已开始清理（08 的 `purging`）的内容跳过，它的消息是有意删除的，检查中途才开始清理的内容也不会被标记；`damaged` 只列目录树中的文件。
- 限流：遇到 `FLOOD_WAIT`/`FLOOD_PREMIUM_WAIT` 时等满 Telegram 给出的时间，再由同一个 Worker 重试，不换 Worker，避免把限流分摊到读取要用的其他 Worker 上。其他错误换下一个成员 Worker；都失败时该频道其余消息记为“未检查”，绝不当作丢失，检查照常记录，`gramdav check` 以非零状态退出。
- 定期：serve 后台运行，下次检查在上一次检查结束（无论是 serve 还是 `gramdav check` 跑的）之后 `[integrity] interval`（默认 `"30d"`）；从未检查过时，从最早的内容写入时间算起。所以频繁重启不会推迟检查。PostgreSQL 会话级咨询锁保证同一时间只有一个检查，第二个 `gramdav check` 报“already running”。
- 命令：`gramdav check` 立即运行一次检查（自己连接 Worker，和 `channel` 命令一样），输出检查的消息数、频道数、丢失数和受损文件数；`gramdav damaged` 列出受损文件：PATH、SIZE（字节）、SLICES、LOST（丢失的切片序号，从 1 起）、CHANNEL。
- 读取：打开文件时若布局中有丢失的切片，直接拒绝，GET 返回 **410 Gone**，即使请求的范围落在完好的切片里。读取时发现消息已不存在，同样标记丢失并返回 410；如果这发生在响应头已发出之后，则断开连接，下次读取在打开时就返回 410。
- 可见性：`/healthz` 增加 `damaged files: N`；每次检查结束记日志，有受损文件时为 Warn；读取发现丢失、拒绝读取受损文件时也记 Warn。
- 配置：`[integrity] interval` 使用 10 引入的 `config.Duration`（`"30d"`、`"1d12h"`、`"12h"`）。
- 验收各项都有自动测试（`e2e/integrity_test.go`），使用真实 rclone、真实 PostgreSQL 和模拟 Telegram，`go test -race ./...` 通过：删除一条切片消息后 `gramdav check` 标出受损文件、`gramdav damaged` 列出路径、大小、切片数和丢失的切片；读取受损文件返回 410（`rclone cat` 失败），读取其他文件正常；读取时发现消息不存在后文件即被列为受损；检查中注入限流后检查等满时间才完成，等待期间其他文件照常读取；正在清理的内容不被检查、不算丢失；查询频道失败时不标记任何丢失并报错；两个检查不会同时运行；serve 按配置间隔反复检查；`/healthz` 报告受损文件数。

**与 issue / spec 的出入**

- 读取受损文件的状态码选 410：rclone 会重试 423、425、429、500、502、503、504、509，受损是永久的，重试没有意义。03 的 `TestGetOfAFileWhoseSliceIsGoneFails` 原来只要求 5xx，现在改为 410。
- HEAD 和 PROPFIND 仍照常返回受损文件的元数据，只有读取内容失败。
- 检查不在批次之间主动放慢；只在 Telegram 要求时等待。

**无法在此验证**

- 没有连接真实 Telegram（13）：已删除消息在 `channels.getMessages` 中的实际返回形式（gotd 实现把缺少的 ID 和非文档消息都当作没有文档）、该方法的限流阈值，以及上百万条切片（约一万次调用）的检查是否会触发限流并波及读取，都没有验证。06 的调度器应接管检查遇到的限流。
- 检查取消已有丢失标记（消息重新出现）的路径没有自动测试：模拟 Telegram 无法让已删除的消息重新出现。对应的 SQL 语义在 psql 中手工验证过。
- `gramdav check` 与运行中的 serve 同时使用同一会话，与 `channel` 命令一样存在 AUTH_KEY_DUPLICATED 的风险（02 已记录，未验证）。
- 检查在运行期间独占一条数据库连接（会话级咨询锁）；大库上 `damaged` 和健康接口的计数耗时没有测。

**评审后修复（2026-12-04）**

- 读取时 Telegram 返回的字节少于该块应有的长度：重新获取消息。消息已不存在、或文档大小与切片存储大小不符时，标记该位置丢失并返回 410（文件出现在 `gramdav damaged` 中）；文档完好时视为暂时故障，重发该块（优先换 Worker），连续三次仍不足则在响应头发出前返回 503（`content.ErrShortRead`），之后断开连接，均不标记丢失。此前这种情况直接返回 410 且不记录。
- `gramdav check` 在 `serve` 运行时不再自己连接 Worker：它在 `check_requests` 表（迁移 0012）插入一行并 NOTIFY，由 `serve` 用自己的连接和调度执行检查，把报告写回该行，命令等待结果后照常输出（另一个检查在跑时仍报“already running”；`serve` 中途停止时报错）。`serve` 停止时命令持有 `db.LockWorkers` 自己检查。上面 AUTH_KEY_DUPLICATED 一条不再适用。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

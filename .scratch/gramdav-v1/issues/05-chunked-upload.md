# 05 大文件分块上传与暂存

Status: resolved
Blocked by: 04

## 目标

rclone 用 Nextcloud 分块协议上传大文件，单个文件可达 100 GB。gramDAV 边接收边切片、边上传到 Telegram，本地只占用有限的暂存。上传失败或 gramDAV 重启时，不能损坏目标路径上的旧文件。

## 范围

### 协议

依据 ADR-0004；rclone v1.76.0 的实际行为见 `prototype-results.md`。

1. **开始上传**：`MKCOL /dav/uploads/<用户>/<上传目录>/` 开始一次上传，上传状态写入数据库。
2. **上传分块**：
   - 以 `PUT .../<起始偏移>-<结束偏移>` 发送，两个偏移都是 15 位十进制数，结束偏移包含在内。
   - 分块按顺序到达。不连续的分块返回 400，rclone 不会这样发。
   - 重发已收到的分块时，以暂存中的数据为准，不采用新收到的内容（ADR-0006）。
3. **提交**：以 `MOVE .../.file` 提交，目标在 `Destination` 头中，可能带 `X-OC-Mtime` 和 `OC-Checksum`。

### 暂存与切片

- 按当前 Worker 的切片大小切片，边接收边上传。
- 每个上传最多占用两个切片的暂存：一个正在上传，一个正在接收。切片被 Telegram 确认后，立即删除它的暂存。
- 上传分块写入暂存后就返回成功。
- 暂存写满（包括磁盘空间不足）时，分块 PUT 最多拖延 4 分钟，然后返回 503，由 rclone 原地重试。

### MOVE 的处理

- **未完成**：Telegram 还没确认全部切片时返回 423，由 rclone 退避重试。
- **提交**：全部切片确认后，在一个数据库事务中提交，然后返回成功。此时 PROPFIND 必须已经能查到该文件。覆盖写时，旧内容按 03 的方式标记为已删除。
- **重复的 MOVE**：提交后一段时间内（可配置，默认 1 小时），重复到达的同一个 MOVE 返回成功。
- **找不到上传**：返回 409，**绝不返回 404**。
- **校验不一致**：`OC-Checksum` 与自己算的 SHA-1 不一致时拒绝提交，旧文件不受影响。

### 取消与重启

- **取消**：收到对上传目录的 DELETE 时，取消该上传，清理暂存和已经发到存储频道的切片。
- **重启**：gramDAV 重启后，清理所有未完成的上传、它们的暂存和已发出的切片，不续传。

## 不在本 issue

- MKCOL 时按每日上限拒绝、限流处理、换 Worker：06。本 issue 中一个上传始终由同一个 Worker 完成。

## 验收

使用真实 rclone（`vendor = nextcloud`，`nextcloud_chunk_size = 64M`）和模拟 Telegram。测试中可以把切片大小和等待时间配置得很小。

- [ ] 上传含多个切片的大文件后，`rclone check` 通过；暂存的峰值不超过两个切片。
- [ ] 某个分块第一次返回错误时，rclone 原地重试，整个上传成功。
- [ ] 模拟 Telegram 确认很慢：MOVE 多次返回 423 之后成功。
- [ ] 暂存写满：分块 PUT 拖延后返回 503，rclone 重试后成功。
- [ ] 上传中途重启 gramDAV，以覆盖写为例：旧文件保留；rclone 重新上传整个文件后成功；没有遗留的暂存和孤儿消息。
- [ ] 中途取消（DELETE 上传目录）后，没有遗留的暂存和孤儿消息。
- [ ] 提交后重复到达的 MOVE 返回成功。

## 参考

- spec：写入
- ADR-0004、ADR-0005、ADR-0006
- `prototype-results.md`：rclone 的等待时间、423 和 503 的效果、状态丢失时 rclone 的行为
- `prototype/ncspike`：一次性代码，包含故障注入的写法

## Comments

**实现（分支 `worktree-agent-a8f66f5593cd0b5ad`）**

- 协议（`internal/webdav/upload.go`）：`/dav/uploads/<凭据>/<上传目录>/` 下，MKCOL 开始上传（201）；`PUT <15 位>-<15 位>` 写入分块，`Content-Length` 必须等于结束 − 起始 + 1，写进暂存后返回 201；`MOVE .file` 提交（新文件 201，覆盖 204），处理 `OC-Checksum` 和 `X-OC-Mtime`；DELETE 上传目录取消（204）。
- 状态码：找不到上传或上传已失败 → 409（MOVE 从不返回 404）；不连续的分块 → 400；暂存满或服务正在关闭 → 503；切片还没全部确认 → 423；同名上传进行中时再 MKCOL → 405；DELETE 不存在的上传目录 → 404（rclone 每次上传前都先 DELETE，把 404 当作成功）。
- 暂存（`internal/content/spool.go`、`upload.go`）：每个上传一个目录 `<spool_dir>/upload-<ID>/`，每个切片一个文件，存明文。最多两个切片文件：一个在接收，一个在上传；Telegram 确认后立即删除。切片按开始上传时选定的 Worker 的切片大小切（加密时取整段数）。重发已收到的分块时跳过已收到的字节，以暂存为准。接收区满时分块 PUT 等待，最多 `Wait`（默认 4 分钟），然后 503；写暂存遇到 ENOSPC 同样处理。
- 提交：MOVE 先等剩余切片确认，最多 `Wait`，仍未完成才返回 423。SHA-1 在接收时计算，与 `OC-Checksum` 不符返回 400 并删除整个上传，旧文件不变。提交经 `tree.Store.PutFileThen`：在同一个事务里写入布局、旧内容按 08 进入保留期、上传记录改为已提交。
- 记录（迁移 `0005_uploads.sql`）：`uploads`（凭据、上传目录名、状态 active/aborted/committed、提交目标和时间）和 `upload_slices`（每条发出的消息，发出后立即写入）。提交的事务删除 `upload_slices` 行，消息从此属于文件。普通 PUT 也这样记录（凭据和名字为空），提交时删除记录，补上 03 留下的孤儿消息缺口。
- 重复的 MOVE：已提交的记录保留 `repeated_move_window`（默认 1 小时），期间同一上传目录、同一目标的 MOVE 返回 204。
- 取消与清理：被取消、失败或闲置超时的上传，删除暂存目录，标记 aborted，删除记录在案且不属于任何内容（`slice_locations`）的消息，再删除记录；删除失败时记录保留，由后台清理定期重试。启动时把所有 active 的上传标为 aborted，删除暂存目录下所有 `upload-<数字>` 目录，后台清理随后删除它们的消息。
- 配置：新增 `[upload]`：`spool_dir`（默认 `/var/lib/gramdav/spool`，相对路径按配置文件所在目录解析）、`repeated_move_window`（默认 1h）、`idle_timeout`（默认 24h）。
- 验收各项都有自动测试（`e2e/upload_test.go`），使用真实 rclone v1.76.0、真实 PostgreSQL 和模拟 Telegram：多切片大文件 `rclone check`（含 `--download`）且暂存峰值不超过两个切片；分块第一次中途断开后重试成功；Telegram 慢时 MOVE 多次 423 后成功；暂存满时 503 后重试成功；覆盖写中途重启，旧文件保留、rclone 重传成功、无遗留暂存和孤儿消息；DELETE 取消后无遗留；重复的 MOVE 成功、1 小时后 409；错误的 `OC-Checksum`；重复和不连续的分块；闲置超时；普通 PUT 被拒、删除消息前重启，重启后消息被删除。

**与 issue / spec 的出入**

- 新增 `idle_timeout`：rclone 上传失败后的清理 DELETE 发到了 `/dav/files/...` 下（rclone 的 bug，见 `prototype-results.md`），到不了上传目录，所以 gramDAV 自己取消长时间没有请求的上传。
- MOVE 不是立刻返回 423：先等最多 `Wait`（与普通 PUT 相同），等不到才 423。rclone 的 423 退避是 5 秒、10 秒……，这样通常一次 MOVE 就够。
- 暂存的是明文，发往 Telegram 时才加密（主密钥本来就在同一台机器上）；目录权限 0700。
- 分块 PUT 到不存在的上传返回 409（issue 未规定）。
- 测试接缝：`app.Options.Middleware` 和 `gramdavtest.WithMiddleware`（在客户端和服务器之间注入故障）。`content.New` 现在返回 error（准备暂存目录、标记上次运行的上传）。`tree.Store.PutFileThen` 让调用者在提交事务里多做一步。

**无法在此验证**

- 没有连接真实 Telegram（13）。
- 磁盘空间不足（ENOSPC）的路径没有自动测试；“暂存写满”的测试靠两个切片的上限触发。
- Linux、Docker、systemd 下 `spool_dir` 的创建和权限（12）。
- 服务关闭时正在发送的切片会被中断；若 Telegram 已经发出这条消息，gramDAV 不知道它的 ID，它会成为孤儿（普通 PUT 同样）。
- 100 GB 级的文件没有实测；测试使用很小的切片。

**评审后修复（2026-12-04）**

- 暂存不再存明文：开启加密时，每个 64 KiB 分段收齐后立即按其文件位置决定的段号加密，写在切片文件中的存储位置；未收齐的分段只在内存中，文件最后的不足一段在提交（MOVE / 普通 PUT 收完）时加密写入。换 Worker 重传、切小时直接发送暂存中的密文，不再重新加密（ADR-0006）。SHA-1 仍按明文计算。上面“暂存的是明文”一条不再成立。
- 服务关闭时不再中断即将发出的切片：关闭后不再开始新切片，字节还没读完的切片在发出前停止；字节已全部读出的切片最多再等 `SendGrace`（默认 30 秒，`app.Options.SendGrace`）完成发送并写入 `upload_slices`，下次启动时随中止的上传一起删除。只有超过这段时间仍未得到 Telegram 答复的切片才会被中断，仍可能成为孤儿。上面“关闭时正在发送的切片会被中断”一条由此收窄。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。
- 关闭加密时，写暂存失败后，已接收的字节数、切片大小和 SHA-1 按整段数据推进，没写进磁盘的字节也算在内。失败的情况包括：磁盘满等到 `Wait`、请求中断、服务关闭、其他写错误。rclone 在 503 后重发该分块时会跳过这些字节，暂存文件中间留下一段零。由于 SHA-1 同样算上了这些字节，`OC-Checksum` 仍然通过，损坏的文件照常提交。现在只计入实际写进暂存的字节（`spool.go` 的 `writeAt` 返回写入的字节数）。开启加密时本来就正确：分段写失败会整段回退。
- 测试接缝：`app.Options.WriteSpool`（传给 `content.Options.WriteSpool`）和 `gramdavtest.Server.SpoolDisk`，可以让暂存所在的磁盘在一次写入中途写满。`TestAChunkCutShortByAFullDiskGets503AndSentAgainLeavesTheFileAsSent` 在加密开启和关闭两种情况下覆盖这条路径：分块写到一半时磁盘满，等满 `Wait` 后返回 503；有空间后重发同一分块，提交后读回的内容与发送的一致。上面“ENOSPC 的路径没有自动测试”一条不再成立。

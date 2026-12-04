# 03 普通 PUT 与 Range 读取

Status: resolved
Blocked by: 02

## 目标

第一次走通完整的写入和读取：rclone 用普通 PUT 写入一个文件，gramDAV 把它切成切片存进存储频道，再通过 Range 读回来。内容暂不加密，加密在 04。

## 范围

### 普通 PUT

- **大小上限**：可配置，默认 64 MiB，应不小于 rclone 的 `nextcloud_chunk_size`。超过上限返回 413。
- **切片**：按 Worker 的切片大小切。默认 1 GiB 时通常只有一个切片；测试里可以配置得很小，以产生多个切片。
- **放置**（ADR-0005）：选已用字节最少的可写存储频道。下面两种频道不可写：
  - 消息数达到上限（默认 50 万，可配置）。
  - 创建者已失效。
- **Worker 选择**：先用最简单的规则，任选一个启用的 Worker。调度规则在 06 实现。
- **上传**：用随机文件名，按大小未知的流上传为文档消息。
- **返回时机**：
  - Telegram 确认、数据库提交之后才返回成功，此时 PROPFIND 已能查到该文件。
  - 最多等 4 分钟，超时返回 503。
  - 返回 503 之后，如果后台上传仍然成功，要删除那条消息，不留下没有记录的切片。
- **校验**：写入时计算 SHA-1，PROPFIND 通过 `oc:checksums` 返回。请求带 `OC-Checksum` 时与自己算的结果比对，不一致就拒绝。
- **修改时间**：支持 `X-OC-Mtime`。

### 数据模型

- 每个文件记录自己的切片布局（切片序号、所在频道、消息 ID、在文件中的范围）和格式版本。
- 一个文件可以有多个切片。
- 一个切片可以有多个位置（副本），但 v1 只实现一个。

### 读取（GET、HEAD）

- 支持 Range：按 `upload.getFile` 的对齐规则取数据，请求不能跨越 1 MiB 边界，取回后再裁剪。
- 任何 Worker 都能读任何切片，读取时使用该 Worker 自己的 `access_hash`。
- `file_reference` 过期（`FILE_REFERENCE_EXPIRED`）时，重新获取消息再试。实测它在 35 分钟到 7.5 小时之间过期。

### 删除与覆盖

旧内容只标记为已删除，不清理频道消息。保留期由 08 实现。

## 不在本 issue

- 加密：04。
- 分块上传：05。
- 调度和限流：06。
- 预读和慢请求重发：07。

## 验收

- [ ] rclone 写入、覆盖、读取从 0 字节到 64 MiB 的多种大小的文件，包括多切片的情况，`rclone check` 通过（含 SHA-1）。
- [ ] 用 `rclone cat --offset --count` 测各种 Range，包括跨 1 MiB 边界和跨切片，内容都正确。
- [ ] 模拟 `FILE_REFERENCE_EXPIRED` 之后，读取仍然成功。
- [ ] 模拟 Telegram 确认时间超过等待上限时返回 503，之后不留下孤儿消息。测试中可以把 4 分钟配置得很短。
- [ ] 存储频道达到消息上限后不再被选中。

## 参考

- spec：写入、读取、存储频道、删除与覆盖
- ADR-0003、ADR-0005
- `prototype-results.md`：rclone 在普通 PUT 失败后会删除目标路径

## Comments

**实现（分支 `worktree-agent-a7445d3dee43bdce9`）**

- 数据模型（迁移 `0003_file_content.sql`）：非空文件的 `nodes.content_id` 指向 `contents`（格式版本、大小、SHA-1、`deleted_at`）；`slices` 记录每个切片在文件中的范围；`slice_locations` 记录切片所在的频道和消息 ID，模型允许多个位置，v1 只写一个。空文件只在 `nodes` 里。Go 侧是 `tree.Layout`（`Format`、`Size`、`SHA1`、`Slices[]{Offset, Size, Locations[]{ChannelID, MessageID}}`）。
- 写入：`content.Store.Put` 先检查目标路径，再放置（`channel.Place`：可写频道中已用字节最少的，相同时取最早的），边读请求体边按 Worker 的切片大小上传，随机文件名；每个切片由任一已连接的频道成员 Worker 上传。全部切片确认后在一个事务里写入布局、更新节点并把旧内容标记为已删除（`tree.Store.PutFile`），然后才返回。请求体收完后最多等 `Wait`（默认 4 分钟），超时返回 503；后台上传之后若成功，立即删除已发出的消息。上传失败、请求体过大、SHA-1 不符、提交失败时同样删除已发出的消息。
- 校验与修改时间：写入时计算 SHA-1，PROPFIND 的 `oc:checksums` 和 PATCH `X-Recalculate-Hash` 返回存储的值；`OC-Checksum` 与计算结果不符返回 400。`X-OC-Mtime` 照常生效，非空文件的 `rclone touch`（PROPPATCH 加 PATCH）可用。
- 读取：GET、HEAD，支持单个 Range。按切片内 1 MiB 对齐的块请求 `upload.getFile` 再裁剪；读取用该 Worker 自己的 `access_hash` 重新获取消息；`FILE_REFERENCE_EXPIRED` 时重新获取消息再试，最多 3 次。第一块取到后才发响应头，所以读不到时返回错误状态；之后出错则断开连接（响应短于 `Content-Length`）。
- 删除与覆盖：删除文件、递归删除目录、覆盖写（普通 PUT、带覆盖的 MOVE、置空）都只把旧内容的 `contents.deleted_at` 置上，频道消息不动。
- 配置：`[webdav] max_put_size`（默认 64 MiB，超过返回 413，未知长度的请求体在读到第 64 MiB + 1 字节时拒绝）、`[channels] max_messages`（默认 500000）。`channel list` 增加 MESSAGES 和 USED 两列，WRITABLE 也考虑消息上限。
- 验收各项都有自动测试（`e2e/content_test.go`），使用真实 rclone、真实 PostgreSQL 和模拟 Telegram，`go test -race ./...` 通过：0 字节到 64 MiB 的多种大小（含多切片）的写入、覆盖、读取，`rclone check` 及 `rclone check --download`，`rclone sha1sum` 与独立计算的 SHA-1 一致；`rclone cat --offset --count` 跨 4 KiB、1 MiB、切片边界和文件末尾；读取中途反复让 `file_reference` 过期；Telegram 确认晚于等待上限时返回 503 且之后没有孤儿消息；频道达到消息上限后不再被选中，全部满时返回 507。

**与 issue / spec 的出入**

- 请求带 `Content-Length` 时，每个切片按已知大小上传（不超过 10 MiB 用普通分段），只有长度未知时才按大小未知的流上传。依据是 02 的记录：小于 10 MiB 的文件用大文件分段上传没有实测。
- 4 分钟从请求体收完时开始计（rclone 的 `--timeout` 也从发完请求体开始计）。等待上限只能由测试通过 `app.Options.ClientWait` 调整，不在配置文件里。
- 消息上限按 gramDAV 记录在该频道里的切片消息数计算（含已标记删除、尚未清理的内容），不是 Telegram 的消息 ID。已用字节按切片的明文大小计算。
- 状态码：没有已连接的 Worker、Worker 授权在上传中失效、Telegram 限流时返回 503；没有可写频道返回 507；切片消息已不存在时读取返回 500（09 再细化）。
- Range 只支持单个范围；多个范围或格式错误时返回完整内容（RFC 9110 允许忽略）。`If-Range` 只与 `Last-Modified` 比较，没有 ETag。对目录 GET 返回 405。
- 读取总是请求 1 MiB 的块，即使只要几个字节。
- 写入文件（含置空）现在和移动、删除一样持有目录树的事务级锁，保证旧内容一定被标记为已删除；锁只在最后的提交事务里持有，不覆盖上传过程。
- 顺带修复 `internal/testenv`：生成的密码以 `-` 开头时，`rclone obscure` 会把它当成参数（偶发的测试失败）。

**无法在此验证**

- 没有连接真实 Telegram（13）。
- 服务关闭时，仍在后台进行的、客户端已放弃的上传会被取消；若 Telegram 此时已发出消息，这条消息会成为孤儿。删除消息失败时只记日志。05 把上传状态写入数据库后再处理。
- 切片大小小于请求体时（只在测试配置中出现），第一个切片的确认若卡住，请求体的读取也会停住，此时 4 分钟的计时还没开始，只能靠客户端自己的超时。
- 每次 PUT 都汇总一次全部 `slice_locations` 来算各频道的用量，大库（百万级切片）上的耗时没有测。读取不汇总。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

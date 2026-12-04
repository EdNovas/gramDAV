# gramDAV

gramDAV 把文件内容存放在 Telegram 频道中，并通过 WebDAV 对外提供访问。它由单一管理员自用，通常作为 mergerfs 合并目录中的一个分支。

## Language

### 存储

**存储频道 (Storage Channel)**:
gramDAV 用来存放切片的 Telegram 私有频道。
_Avoid_: 群组、存储桶、bucket

**切片 (Slice)**:
文件内容中的一段连续数据，对应存储频道里的一条文档消息。
_Avoid_: 分块、chunk、part（分别指 rclone 的上传分块和 Telegram 的上传分段）

**副本 (Replica)**:
同一切片在另一个存储频道中的额外一份。
_Avoid_: 备份（专指元数据备份）、镜像

**保留期 (Retention Period)**:
内容被删除或覆盖后，其切片仍留在存储频道中的时间。
_Avoid_: 回收站、缓存期

**受损文件 (Damaged File)**:
至少有一个切片已经无法从任何存储频道取回的文件。
_Avoid_: 丢失文件、坏文件

### 传输

**上传分块 (Upload Chunk)**:
WebDAV 客户端上传大文件时，单次请求发送的一段数据。多个上传分块会拼入同一个切片，两者大小互不相关。
_Avoid_: 切片、分片

**暂存 (Spool)**:
已收到但尚未被 Telegram 确认的切片数据在本地磁盘上的临时副本，切片被确认后即删除。
_Avoid_: 缓存、写缓存

**Worker**:
gramDAV 已登录、用来收发文件内容的 Telegram 用户账号。Bot 不是 Worker。
_Avoid_: 账户、账号（单独使用时有歧义）、Bot、客户端

**调度 (Scheduling)**:
为一次传输选择由哪个 Worker 执行。
_Avoid_: 负载均衡（与放置混淆）

**限流 (Flood Wait)**:
Telegram 要求某个 Worker 在若干秒内不再发起同类请求，包括 `FLOOD_WAIT`，以及只针对非 Premium 账号的 `FLOOD_PREMIUM_WAIT`。
_Avoid_: 封禁、每日上限

**每日上限 (Daily Cap)**:
一个 Worker 每天最多上传的数据量，由管理员设定，不是 Telegram 公布的限制。
_Avoid_: 配额（专指 WebDAV 报告的容量）

**放置 (Placement)**:
为新内容选择存入哪个存储频道。
_Avoid_: 负载均衡（与调度混淆）

### 访问

**访问凭据 (Access Credential)**:
WebDAV 客户端登录 gramDAV 时使用的用户名和密码，可以设为只读。它与 Worker 无关。
_Avoid_: 用户、账户

**配额 (Quota)**:
gramDAV 通过 WebDAV 向客户端报告的总容量和可用容量。
_Avoid_: 每日上限

### 安全

**主密钥 (Master Key)**:
保护所有文件密钥和 Worker 会话的密钥，存放在数据库之外。
_Avoid_: 密码、口令

**文件密钥 (File Key)**:
只用于加密一个文件内容的随机密钥，由主密钥加密后保存。
_Avoid_: 主密钥、数据密钥

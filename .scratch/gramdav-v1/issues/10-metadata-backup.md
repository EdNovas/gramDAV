# 10 元数据备份

Status: resolved
Blocked by: 03

## 目标

定期把 PostgreSQL 备份到另一块物理盘，并写明恢复步骤。

## 范围

- **`gramdav backup`**：调用 `pg_dump` 生成一份备份，写到配置的目录，然后删除超过保留天数的旧备份。
- **定期运行**：`serve` 默认每 6 小时运行一次备份，备份保留 14 天，两项都可配置。
- **备份失败**：失败时 `serve` 继续运行，并在日志和健康接口中显示失败。
- **Docker**：镜像里包含与数据库服务器版本匹配的 `pg_dump`。
- **恢复步骤文档**：写明怎样恢复，并说明 ADR-0003 列出的后果：
  - 最后一次备份之后写入的文件会丢失。
  - 恢复的备份如果早于保留期，部分记录会指向已清理的切片。恢复后要运行 `gramdav check`（09）。

## 验收

- [ ] `gramdav backup` 生成的备份能用 `pg_restore` 恢复。恢复到空库后，gramDAV 能正常列目录、读文件。
- [ ] 超过保留天数的备份被删除。
- [ ] `pg_dump` 不可用或执行失败时，`serve` 继续运行，并报告备份失败。

## 参考

- spec：元数据
- ADR-0003

## Comments

**实现（分支 `worktree-agent-a27cce113d8426d58`）**

- `gramdav backup`：运行 `pg_dump --format=custom --no-password`，输出先写到 `gramdav-<时间>.dump.partial-<随机数>`，同步到磁盘后改名为 `gramdav-YYYYMMDDTHHMMSSZ.dump`（备份开始的 UTC 时间），权限 0600。成功后删除早于保留期的备份，以及同样早于保留期的中断备份残留；目录里其他文件不动。失败时不删除任何旧备份，也不留下文件。数据库密码不放在 `pg_dump` 的命令行上（本机用户都能在进程列表里看到），而是放进 `PGPASSWORD`；URL 和 key=value 两种连接串都处理。
- 配置 `[backup]`：`dir`（备份目录）、`interval`（默认 `6h`）、`retention`（默认 `14d`）、`pg_dump`（默认 `pg_dump`，可写绝对路径）。新增 `config.Duration`，写法如 `90m`、`6h`、`14d`、`1d12h`。
- `serve`：后台每隔 `interval` 备份一次，从目录里最新一份备份的时间算起，所以重启既不会多备份也不会推迟备份；手动 `gramdav backup` 也会推后下一次。失败时记错误日志（`metadata backup failed`），一个间隔后再试，`serve` 照常运行。`/healthz` 增加一行 `backup: ...`：最近一次备份的时间和文件、下次时间，失败时是 `backup: FAILED at ...: 原因`，没配置目录时是 `backup: off ...`。健康接口仍返回 200。
- 恢复步骤写在 `docs/restore.md`，包括 ADR-0003 的后果：最后一次备份之后写入的文件会丢失；恢复的备份早于保留期时，部分记录指向已清理的切片，恢复后运行 `gramdav check`（09）和 `gramdav damaged`。
- 验收各项都有自动测试（`e2e/backup_test.go`、`internal/cli/backup_test.go`、`internal/config/config_test.go`），使用真实 `pg_dump`/`pg_restore`、真实 PostgreSQL、真实 rclone 和模拟 Telegram：rclone 写入多切片文件、空文件和多层目录后备份，用文档里的 `pg_restore` 命令恢复到空库，在恢复的库上启动第二个 gramDAV，`rclone check --download` 通过；超过保留期的备份和残留被删除，保留期内的和无关文件保留；`pg_dump` 不存在、执行失败时 `/healthz` 报告失败，WebDAV 继续可用；`serve` 启动时没有近期备份就立即备份，之后按间隔备份，有近期备份时等到间隔满。

**与 issue / spec 的出入**

- `[backup] dir` 没有默认值，不配置时 `serve` 不备份，在日志和 `/healthz` 里提示。spec 要求备份写到与数据库不同的物理盘，这个位置无法默认；做成必填会让现有配置和测试都无法加载。示例配置里填了这一项。
- gramDAV 不创建备份目录：备份盘没挂载时应当失败，而不是写到系统盘。
- 失败后一个完整间隔（默认 6 小时）后才重试，没有更短的重试间隔。
- 本工单不改 Dockerfile（11 负责），要求记在给 11 的说明里：镜像要带主版本不低于数据库服务器的 `pg_dump` 和 `pg_restore`。
- 测试可以用新的环境变量 `GRAMDAV_TEST_PG_BIN` 指定 `pg_dump`/`pg_restore` 所在目录；不设时从 PATH 找，找不到就跳过需要它们的测试。

**无法在此验证**

- Docker 镜像中的 `pg_dump` 版本（本机没有 Docker，11 处理）。
- 以非超级用户角色恢复只手动验证过一次（数据库属主角色，`--no-owner`），自动测试以超级用户运行。
- `pg_dump` 主版本低于服务器时的报错只依据 PostgreSQL 文档，本机只有 17。
- 日志中的失败记录没有自动测试断言，只断言了 `/healthz`。

**评审后修复（2026-12-04）**

- 备份默认开启：`[backup]` 新增 `enabled`（默认 `true`），开启而没有 `dir` 时 `serve` 拒绝启动（与没有主密钥时一样），要不备份必须明确写 `enabled = false`，此时日志和 `/healthz` 显示 `backup: off`。上面“`dir` 不配置时 `serve` 不备份”一条不再成立。测试服务器默认 `enabled = false`，备份相关测试开启它并给出目录。
- `[backup] retention` 改名为 `keep`（`config.Backup.Keep`），“保留期”只指内容的保留期。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

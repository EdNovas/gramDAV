# 01 项目骨架与只含元数据的目录树

Status: resolved

## 目标

建立 gramDAV 的单个二进制、PostgreSQL 表结构和测试框架。完成后，未经修改的 rclone（`vendor = nextcloud`）能对 gramDAV 完成所有不涉及文件内容的操作：建目录、列目录、创建空文件、改名和移动、删除、查看配额。这一步不连接 Telegram。

## 范围

- **二进制与配置**：Go 模块，生成单个二进制 `gramdav`，用子命令管理。配置文件至少包含 PostgreSQL 连接、主密钥文件路径、监听地址和配额。
- **初始化**：
  - `gramdav init` 生成随机主密钥文件（权限 0600），然后执行数据库迁移。主密钥文件已存在时拒绝覆盖。
  - `gramdav serve` 找不到主密钥文件时拒绝启动。
- **访问凭据**：命令支持添加（可设为只读）、列出、删除。密码只保存哈希。
- **WebDAV 端点和认证**：
  - 端点为 `/dav/files/<用户>/`，使用 HTTP Basic 认证。
  - `<用户>` 必须是当前已认证的访问凭据的名字。所有访问凭据看到的是同一棵目录树。
  - 只读访问凭据发起写操作时返回 403。
- **支持的方法**：
  - OPTIONS
  - PROPFIND（Depth 0 和 1）
  - MKCOL
  - DELETE
  - MOVE（包括 `Overwrite`）
  - PROPPATCH（修改时间）
  - 空文件的 PUT：只写数据库，支持 `X-OC-Mtime`。非空 PUT 暂时返回 501，由 03 实现。
  - COPY 返回 501。v1 不支持服务端复制，见 12。
- **PROPFIND 属性**：返回 rclone 需要的大小、修改时间、资源类型、`quota-used-bytes` 和 `quota-available-bytes`。配额总量来自配置，已用量是目录树中所有文件的大小之和。
- **健康接口**：数据库可用时返回 200。
- **目录表结构**：要能支撑百万级文件。按“父目录 + 名字”建唯一索引。改名和移动目录只改数据库，不逐个改写子项（ADR-0003）。
- **测试框架**：使用真实的 PostgreSQL 和真实的 rclone 二进制，路径由环境变量给出。测试里启动 gramDAV，再用 rclone 操作它。

## 不在本 issue

- Telegram、文件内容、加密。

## 验收

- [ ] `gramdav init` 生成主密钥并完成迁移；再次运行不会覆盖已有的密钥。
- [ ] 集成测试用 rclone 完成以下操作：
  - `mkdir`
  - `touch`（空文件）
  - `lsjson`，大小和修改时间正确
  - `moveto` 改名文件
  - `move` 移动整个目录
  - `rmdir`
  - `purge`
  - `about`，显示配额
- [ ] 只读访问凭据能列目录，写操作被拒绝。
- [ ] 用户名或密码错误时返回 401；路径中的用户名与访问凭据不符时请求被拒绝。
- [ ] 移动一个含 1000 个文件的目录时，执行的数据库语句数量是常数，与文件数无关。
- [ ] COPY 返回 501，源文件和目标路径都不受影响。

## 参考

- spec：目标、WebDAV、部署与管理、测试
- ADR-0003、ADR-0004
- `prototype/ncspike`：一次性代码，展示了 rclone 实际发出的请求和需要的属性

## Comments

**实现（分支 `worktree-agent-ae8c43f1ae413df04`）**

- 模块 `gramdav` 位于仓库根目录：`cmd/gramdav`（二进制），`internal/{cli,app,config,masterkey,db,credential,tree,webdav}`，测试框架 `internal/testenv`（PostgreSQL、rclone）和 `internal/gramdavtest`（进程内启动 gramDAV），rclone 驱动的验收测试在 `e2e/`。
- 配置为 TOML，示例和全部键见 `gramdav.example.toml`。迁移是嵌入二进制的 `internal/db/migrations/NNNN_*.sql`。
- 测试：`GRAMDAV_TEST_DATABASE_URL=… GRAMDAV_TEST_RCLONE=… go test ./...`，未设置时跳过。验收清单中的各项都有对应测试，使用 rclone v1.76.0 和 PostgreSQL 17 通过。移动目录的测试记录的语句数为 7（认证 1 条 + 事务 6 条），2 个文件和 1000 个文件相同。

**与 issue / spec 的出入**

- 另外实现了 `PATCH` + `X-Recalculate-Hash: sha1`，PROPFIND 也返回 `oc:checksums`。rclone v1.76.0 的 nextcloud 模式在每次上传和每次 PROPPATCH 之后，如果拿不到 SHA-1，就用这个 PATCH 向服务端要；PATCH 失败时 `rclone touch` 直接报错。目前只有空文件，SHA-1 是常量，03 需要换成真实值。
- 密码由 gramDAV 生成（192 位随机），只存 SHA-256。没有提供管理员自选密码。
- `serve` 启动时自动执行未完成的迁移；另加了 `gramdav migrate` 命令（`init` 在生成密钥后迁移失败时用它补做）。
- 状态码的取舍：路径用户名与凭据不符、只读凭据写入、MOVE 到自身或自身子目录都返回 403；`Overwrite: F` 且目标存在返回 412；父目录不存在返回 409；PROPFIND 的 Depth 为 infinity 或缺省返回 403。
- 健康接口为 `GET /healthz`。GET/HEAD 暂返回 405（03 实现），`/dav/uploads/` 返回 501（05 实现）。

**无法在此验证**

- 配额已用量非零的情形：本 issue 只能创建空文件，测试只验证了已用量为 0、总量和可用量来自配置。03 应补上非零断言。
- 百万级文件的实际耗时没有测，只验证了移动目录的语句数与文件数无关。
- 已知竞争：删除目录的同时往其中新建条目，删除会因外键冲突返回 500，rclone 重试即可。

2026-12-04，已完成并合入集成分支 `gramdav-v1`（含代码评审后的修复）。gofmt、go vet 和 `go test -race ./...` 全部通过（真实 PostgreSQL 17、rclone v1.76.0、模拟 Telegram）。需要真实 Telegram 的部分留给 13。

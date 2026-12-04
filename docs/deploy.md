# 部署 gramDAV

本文说明怎样在裸 Linux（systemd）或 Docker 上运行 gramDAV，怎样配置 Worker、存储频道、rclone 和 mergerfs，以及备份、监控和已知风险。术语见根目录的 `CONTEXT.md`。

整体结构：

```
应用（播放器、下载器……）
  └─ /mnt/media            mergerfs 合并目录
       ├─ /mnt/local       本地盘分支（RW）：新文件先写到这里
       └─ /mnt/gramdav     rclone 挂载分支（NC）：只读写已有文件，不新建
             └─ rclone ─ HTTPS ─ 反向代理（TLS）─ HTTP ─ gramDAV ─┬─ PostgreSQL（元数据）
                                                                  └─ Telegram 存储频道（文件内容）
定时任务：rclone move /mnt/local → gramdav:，然后刷新挂载的目录缓存
```

gramDAV 不应作为不可再生数据的唯一存放处。

## 准备

- 一台 Linux 机器（amd64 或 arm64）。
- PostgreSQL。gramDAV 的测试和 Docker 部署用的都是 PostgreSQL 17。元数据备份用的 `pg_dump`、`pg_restore` 主版本号不能低于数据库服务器。
- 在 <https://my.telegram.org> 申请的 `api_id` 和 `api_hash`，所有 Worker 共用一组。
- 2–3 个由管理员本人持有、不是主号的 Telegram **用户账号**作为 Worker（ADR-0001，不支持 Bot）。
- 磁盘：
  - 暂存（`[upload] spool_dir`）：每个进行中的上传（分块上传和普通 PUT）最多占两个切片，按 2 × 切片大小 × rclone `--transfers` 预留，默认切片 1 GiB。
  - rclone 的读取缓存（`--vfs-cache-mode full`），按要缓存的影音大小预留。
  - mergerfs 的本地盘分支，存放还没上传的新文件。
  - **另一块物理盘**放元数据备份，不能和数据库在同一块盘上。

## 构建二进制

裸 Linux 和 Docker 使用同一个静态二进制，构建命令相同（Dockerfile 里也是这条命令）：

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o gramdav ./cmd/gramdav
# ARM64 机器：
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o gramdav ./cmd/gramdav
```

需要 Go 1.26 或更新版本。没有 Go 时，也可以用 Docker 构建出同一个二进制：

```sh
docker build --target binary --output type=local,dest=dist .   # 得到 dist/gramdav
```

`gramdav help` 列出所有命令。每个命令都读取配置文件：`-config PATH`，否则 `$GRAMDAV_CONFIG`，否则 `/etc/gramdav/gramdav.toml`。

## 方式一：裸 Linux 与 systemd

单元文件是 `deploy/gramdav.service`。它以系统用户 `gramdav` 运行 `/usr/local/bin/gramdav serve -config /etc/gramdav/gramdav.toml`，主密钥和暂存放在 `/var/lib/gramdav`，文件系统其余部分只读，只有备份目录可写。

1. **用户和目录。**

   ```sh
   sudo useradd --system --home-dir /var/lib/gramdav --shell /usr/sbin/nologin gramdav
   sudo install -d -o gramdav -g gramdav -m 0700 /var/lib/gramdav
   sudo install -d -o root -g gramdav -m 0750 /etc/gramdav
   sudo install -m 0755 gramdav /usr/local/bin/gramdav
   ```

2. **数据库。** 本机 PostgreSQL 可以用 Unix 套接字和 peer 认证，不需要密码：

   ```sh
   sudo -u postgres createuser gramdav
   sudo -u postgres createdb --owner=gramdav gramdav
   ```

   对应的连接串是 `postgres://gramdav@/gramdav?host=/var/run/postgresql`。数据库在别的机器上时，用带密码的 URL，并按需要开启 `sslmode`。

3. **配置文件。** 以仓库里的 `gramdav.example.toml` 为模板，每一项都有说明：

   ```sh
   sudo install -o root -g gramdav -m 0640 gramdav.example.toml /etc/gramdav/gramdav.toml
   sudoedit /etc/gramdav/gramdav.toml
   ```

   至少要改：`[database] url`、`[telegram] api_id` 和 `api_hash`、`[webdav] quota`、`[backup] dir`。`[http] listen` 保持 `127.0.0.1:8080`，由反向代理对外提供 TLS。

4. **备份目录**，在另一块物理盘上。gramDAV 不会自己创建它：

   ```sh
   sudo install -d -o gramdav -g gramdav -m 0700 /mnt/backup-disk/gramdav
   ```

   备份目录不是 `/mnt/backup-disk/gramdav` 时，同时修改单元文件里的 `ReadWritePaths=`，否则 gramDAV 写不进去。

5. **初始化**：生成主密钥（`/var/lib/gramdav/master.key`），建立数据库表。然后立刻按“备份”一节保存主密钥的离线副本。

   ```sh
   sudo -u gramdav gramdav init
   ```

6. **Worker 和存储频道**，见下面“Worker 与存储频道”一节。也可以在启动之后再做，但建频道时要先停止服务。

7. **安装并启动服务。**

   ```sh
   sudo install -m 0644 deploy/gramdav.service /etc/systemd/system/gramdav.service
   sudo systemd-analyze verify /etc/systemd/system/gramdav.service
   sudo systemctl daemon-reload
   sudo systemctl enable --now gramdav
   curl -s http://127.0.0.1:8080/healthz
   journalctl -u gramdav -f
   ```

   `systemd-analyze verify` 没有输出表示单元文件没有问题；它会检查 `/usr/local/bin/gramdav` 是否存在，所以要先装好二进制。

之后的管理命令都以 `gramdav` 用户运行，例如 `sudo -u gramdav gramdav worker list`。

## 方式二：Docker

`deploy/docker/compose.yaml` 运行两个服务：`gramdav`（用仓库根目录的 `Dockerfile` 构建）和 `db`（PostgreSQL 17）。镜像里的二进制与裸 Linux 相同，另外带有与数据库主版本一致的 `pg_dump` 和 `pg_restore`（构建参数 `PG_MAJOR`，默认 17，换数据库版本时两处一起改）。容器以 uid 10001 运行。

以下命令都在 `deploy/docker` 目录里运行：

```sh
cd deploy/docker
echo "POSTGRES_PASSWORD=$(openssl rand -hex 24)" > .env
chmod 600 .env
$EDITOR gramdav.toml      # [database] url 里的 PASSWORD 换成上面的密码；填 [telegram]、[webdav] quota
sudo install -d -o 10001 -g 10001 -m 0700 state                      # 主密钥和暂存
sudo install -d -o 10001 -g 10001 -m 0700 /mnt/backup-disk/gramdav   # 另一块物理盘上的备份目录
docker compose build
docker compose run --rm gramdav init
docker compose up -d
docker compose ps         # gramdav 的状态约一分钟内变为 healthy
curl -s http://127.0.0.1:8080/healthz
```

- `gramdav.toml` 以只读方式挂载为 `/etc/gramdav/gramdav.toml`，路径都是容器里的路径：主密钥和暂存在 `/var/lib/gramdav`（宿主机的 `./state`），备份在 `/backups`（宿主机的 `/mnt/backup-disk/gramdav`）。其他配置项见 `gramdav.example.toml`。
- 端口只发布在宿主机的 `127.0.0.1:8080`，由宿主机上的反向代理提供 TLS。
- 镜像的 `HEALTHCHECK` 每 30 秒请求一次 `/healthz`，数据库连不上时变为 unhealthy。
- 运行中的管理命令：`docker compose exec gramdav gramdav <命令>`，例如 `docker compose exec gramdav gramdav worker login alice`（交互式，需要终端）。`serve` 没在运行时用 `docker compose run --rm gramdav <命令>`。`channel create` 和 `channel sync` 只能在 `serve` 停止时运行（见下一节）：先 `docker compose stop gramdav`，再用 `docker compose run --rm gramdav channel create`，最后 `docker compose start gramdav`。
- 主密钥在宿主机的 `deploy/docker/state/master.key`，同样要保存离线副本。

## Worker 与存储频道

1. **登录 Worker。** 每个要做 Worker 的 Telegram 用户账号运行一次，名字自取：

   ```sh
   gramdav worker login alice
   ```

   按提示输入手机号、Telegram 发来的验证码和两步验证密码。验证码和密码不落盘，会话用主密钥加密后存进数据库。只能登录用户账号。

2. **建存储频道。** 每个 Worker 建 2 个私有频道，所有 Worker 都加入所有频道并担任管理员。`channel create` 和 `channel sync` 直接用 Worker 的 Telegram 会话，而一个会话不能同时被两个进程使用，所以 `serve` 运行时它们会拒绝执行，提示先停止 `serve`：

   ```sh
   systemctl stop gramdav    # Docker：docker compose stop gramdav；serve 还没启动过时跳过
   gramdav channel create
   gramdav worker list       # DC、Premium、切片大小、上传上限、状态
   gramdav channel list      # 频道、创建者、成员、消息数、是否可写
   systemctl start gramdav   # Docker：docker compose start gramdav
   ```

3. **让 serve 用上它们。** `serve` 启动时连接所有 Worker。运行中的 `serve` 每 10 分钟刷新一次 Worker，`serve` 运行时登录的 Worker 最晚 10 分钟后开始工作。

`serve` 运行时，`serve` 本身就占用 Worker 的会话，所以同一个数据库上只能运行一个 `serve`，第二个会拒绝启动；`gramdav check` 交给运行中的 `serve` 执行，并等待它的结果。

**新增 Worker：** 先 `gramdav worker login carol`（`serve` 可以在运行），再停止 `serve`，运行 `gramdav channel create`，然后启动 `serve`。`channel create` 会给 carol 建 2 个频道，并让所有 Worker 加入所有频道（等于再跑一次 `gramdav channel sync`）。只想让新 Worker 加入已有频道、不建新频道时，运行 `gramdav channel sync`，同样要先停止 `serve`。然后按新的 Worker 数调整 rclone 的 `--transfers`。

**Worker 失效**（它的 Telegram 账号被封、会话被吊销）时，gramDAV 自动停用它，日志、`/healthz` 和指标 `gramdav_worker_state{state="disabled"}` 都会显示。它建的频道不再接收新文件，但其他 Worker 照常读取。它的 Telegram 账号还在时，用同一个名字重新 `gramdav worker login` 即可恢复。

按 Worker 调整切片大小、同时上传数、每日上限等，见 `gramdav.example.toml` 的 `[worker]` 和 `[workers.NAME]`。

## 访问凭据

WebDAV 客户端用访问凭据登录，它与 Worker 无关：

```sh
gramdav credential add alice              # 只打印一次密码
gramdav credential add -read-only viewer  # 只读
gramdav credential list
gramdav credential remove viewer
```

端点是 `/dav/files/<凭据名>/`，每个凭据只能访问自己名下的这个路径，所有凭据看到的是同一个目录树。

## TLS 与反向代理

gramDAV 只说 HTTP，**TLS 由反向代理负责**。反向代理要做到：

- 只转发 `/dav/`，并且原样保留路径（不加、不去前缀）。`/healthz` 和 `/metrics` 不需要登录，不要暴露到公网。
- 不限制请求体大小，不缓冲请求体：上传分块 64 MiB，边收边传给 Telegram。
- 读超时至少 5 分钟：gramDAV 在等 Telegram 时最多拖 4 分钟才回应（MOVE 返回 423、暂存满时返回 503），然后由 rclone 重试。
- 放行所有 WebDAV 方法（PROPFIND、PROPPATCH、MKCOL、MOVE、DELETE、PATCH 等）。

Caddy（自动申请证书，默认不缓冲、不限时）：

```
dav.example.com {
	handle /dav/* {
		reverse_proxy 127.0.0.1:8080
	}
	respond 404
}
```

nginx：

```nginx
server {
    listen 443 ssl;
    server_name dav.example.com;
    ssl_certificate     /etc/letsencrypt/live/dav.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/dav.example.com/privkey.pem;

    location /dav/ {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        client_max_body_size 0;
        proxy_request_buffering off;
        proxy_buffering off;
        proxy_read_timeout 600s;
        proxy_send_timeout 600s;
    }
}
```

## rclone 远端

gramDAV 只保证未经修改的 rclone 能用（v1 不承诺 Finder 或 Windows 直连）。用 Nextcloud 模式配置 WebDAV 远端：

```sh
rclone config create gramdav webdav \
  url=https://dav.example.com/dav/files/alice \
  vendor=nextcloud user=alice pass=访问凭据的密码 \
  nextcloud_chunk_size=64M
```

得到的配置（`rclone config file` 显示位置）：

```ini
[gramdav]
type = webdav
url = https://dav.example.com/dav/files/alice
vendor = nextcloud
user = alice
pass = （rclone 混淆后的密码）
nextcloud_chunk_size = 64M
```

- `url` 以 `/dav/files/<凭据名>` 结尾，`user` 是同一个凭据名。
- `vendor = nextcloud`：大文件走 Nextcloud 分块上传（ADR-0004），并支持修改时间和 SHA-1。
- `nextcloud_chunk_size = 64M`：不大于 64 MiB 的文件用普通 PUT，更大的分块上传。gramDAV 的 `[webdav] max_put_size` 默认也是 64 MiB，不能比它小。
- **`--transfers` 不超过 Worker 数**（每个 Worker 默认同时只上传 1 个切片；调大了 `concurrent_uploads` 时，不超过所有 Worker 的 `concurrent_uploads` 之和）。多出来的传输只会排队等待，可能超时。rclone 默认 `--transfers 4`，两三个 Worker 时要显式调小，`rclone move` 和 `rclone mount` 都一样。
- 不要调小 `--timeout`（默认 5 分钟）和 `--low-level-retries`（默认 10）。Telegram 慢或限流时，gramDAV 靠 423 和 503 让 rclone 退避重试，按默认设置推算，一次上传可以等约 40 分钟而不失败（推算值，没有实测跑满）。
- 检查：`rclone about gramdav:` 显示配额，`rclone lsd gramdav:` 列出目录。

## rclone 挂载

```sh
rclone mount gramdav: /mnt/gramdav \
  --vfs-cache-mode full \
  --vfs-cache-max-size 500G \
  --cache-dir /var/cache/rclone \
  --transfers 2 \
  --rc --rc-addr 127.0.0.1:5572 --rc-no-auth \
  --allow-other
```

- **`--vfs-cache-mode full`**：读取缓存放在本地盘。gramDAV 只做内存预读，没有磁盘缓存；播放过的内容由 rclone 缓存，再次播放和拖动不再经过 Telegram。按磁盘大小设置 `--vfs-cache-max-size`。
- `--transfers 2`：通过挂载写回的文件（修改 gramDAV 分支上的已有文件）也受“不超过 Worker 数”的限制，按自己的 Worker 数填写。
- `--rc ...`：打开 rclone 的远程控制接口，只监听本机，供下面的 `vfs/refresh` 使用。
- `--allow-other`：让 mergerfs 和其他用户访问挂载，非 root 运行时需要在 `/etc/fuse.conf` 里打开 `user_allow_other`。

用 systemd 运行挂载的例子（`/etc/systemd/system/rclone-gramdav.service`）：

```ini
[Unit]
Description=rclone mount of gramDAV
Wants=network-online.target
After=network-online.target gramdav.service

[Service]
Type=notify
ExecStart=/usr/bin/rclone mount gramdav: /mnt/gramdav --config /etc/rclone/rclone.conf \
  --vfs-cache-mode full --vfs-cache-max-size 500G --cache-dir /var/cache/rclone \
  --transfers 2 --rc --rc-addr 127.0.0.1:5572 --rc-no-auth --allow-other
ExecStop=/bin/fusermount -uz /mnt/gramdav
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

## mergerfs

把本地盘和 gramDAV 挂载合并成一个目录。**gramDAV 分支设为 NC**（no create），新文件因此总是先写到本地盘；gramDAV 分支上已有的文件照常读、改、改名和删除。

```sh
mergerfs -o allow_other,category.create=ff,cache.files=partial,dropcacheonclose=true,fsname=media \
  /mnt/local=RW:/mnt/gramdav=NC /mnt/media
```

或写进 `/etc/fstab`：

```
/mnt/local=RW:/mnt/gramdav=NC  /mnt/media  fuse.mergerfs  allow_other,category.create=ff,cache.files=partial,dropcacheonclose=true,fsname=media,x-systemd.requires=rclone-gramdav.service  0 0
```

- `category.create=ff`：新文件和新目录建在第一个允许新建的分支上，也就是本地盘。
- 应用只访问 `/mnt/media`，不要直接写 `/mnt/gramdav`。

## 上传：从本地分支运行 rclone move

定时把本地分支里的新文件移到 gramDAV。**从本地分支运行 `rclone move`，目标直接写远端 `gramdav:`**，不要经过挂载：

```sh
rclone move /mnt/local gramdav: \
  --transfers 2 \
  --min-age 15m \
  --delete-empty-src-dirs
```

- `--transfers` 同样不超过 Worker 数。
- `--min-age 15m` 跳过可能还在写入的文件。
- 每个文件上传成功后，rclone 才删除本地的这个文件。上传失败的文件留在本地，下次再传。所有 Worker 都达到每日上限后，新的分块上传会被拒绝（503），大文件留到第二天。

### 刷新挂载的目录缓存

**`rclone move` 之后必须刷新挂载的目录缓存**：本地文件已删除，挂载却还不知道 gramDAV 里多了这个文件，在目录缓存过期（`--dir-cache-time`，默认 5 分钟）之前，文件会从合并目录里暂时消失。

```sh
rclone rc --url http://127.0.0.1:5572/ vfs/refresh recursive=true
# 只刷新某个目录：
rclone rc --url http://127.0.0.1:5572/ vfs/refresh dir=movies recursive=true
```

也可以给挂载进程发 `SIGHUP`，清空它全部的目录缓存。

文件消失的窗口从每个文件移走开始，到刷新为止。文件多时，可以按目录分批运行 `rclone move`，每批之后立刻刷新该目录。

用 systemd 定时运行的例子：

```sh
#!/bin/sh
# /usr/local/bin/gramdav-upload
rclone move /mnt/local gramdav: --config /etc/rclone/rclone.conf \
  --transfers 2 --min-age 15m --delete-empty-src-dirs
status=$?
rclone rc --url http://127.0.0.1:5572/ vfs/refresh recursive=true
exit $status
```

```ini
# /etc/systemd/system/gramdav-upload.service
[Unit]
Description=Move new files from the local disk to gramDAV
After=rclone-gramdav.service

[Service]
Type=oneshot
ExecStart=/usr/local/bin/gramdav-upload

# /etc/systemd/system/gramdav-upload.timer
[Unit]
Description=Move new files to gramDAV every 30 minutes

[Timer]
OnCalendar=*:0/30
Persistent=true

[Install]
WantedBy=timers.target
```

然后 `systemctl enable --now gramdav-upload.timer`。

## 不支持服务端复制

gramDAV 不支持 WebDAV 的 COPY，返回 501（ticket 12 的决定）。

- **在 gramDAV 内部用 rclone 复制会失败**，例如 `rclone copy gramdav:a gramdav:b`：同一个远端内复制时 rclone 一定发 COPY，失败后不会改成“下载再上传”。
- **通过挂载复制不受影响**，例如 `cp /mnt/media/a.mkv /mnt/media/b.mkv`：那是先读再写，新文件落到本地盘，再由 `rclone move` 上传。
- 移动和改名不受影响：`rclone move gramdav:a gramdav:b`、在挂载里 `mv`，都在服务端完成，不重传内容。

## 备份

- **主密钥另存离线副本。** 主密钥文件（裸 Linux：`/var/lib/gramdav/master.key`；Docker：`deploy/docker/state/master.key`）保护所有文件密钥和 Worker 会话，它不在数据库里，也不在元数据备份里。`gramdav init` 之后立刻把它的内容（64 个十六进制字符）存一份离线副本，例如放进密码管理器，或者打印出来锁好。丢了它，加密的文件都无法读取，Worker 也要重新登录。
- **元数据备份放在另一块物理盘。** PostgreSQL 是唯一知道哪些消息组成哪个文件的地方，存储频道里的消息不自描述。`serve` 每 6 小时 `pg_dump` 一次到 `[backup] dir`，保留 14 天；`gramdav backup` 立即备份一次。没有配置 `[backup] dir` 时 `serve` 拒绝启动；确实不要备份时，要在 `[backup]` 里明确写 `enabled = false`。备份目录必须在与数据库不同的物理盘上，gramDAV 不会自己创建它，盘没挂载时备份失败并告警（`gramdav_backup_failing`），不会写到系统盘。
- **恢复元数据备份**的步骤和后果见 [restore.md](restore.md)（包括 Docker 下的命令）。只有数据库损坏或丢失时才需要它。

### 找回删除的文件

这与恢复元数据备份是两回事。被删除或覆盖的文件内容在**保留期**（`[retention] period`，默认 7 天）内仍留在存储频道里，可以用 `gramdav restore` 放回目录，服务不用停：

```sh
gramdav restore list /movies          # 列出 /movies 下保留期内的内容：ID、删除时间、大小、原路径
gramdav restore 123                   # 放回原路径
gramdav restore -to /movies/old.mkv 123
gramdav restore -overwrite 123        # 原路径上已有文件时，替换它（被替换的进入保留期）
```

之后按上面的方法刷新挂载的目录缓存。普通 PUT 覆盖失败后 rclone 会删除旧文件，这种文件也能这样找回。保留期过后，内容的消息被删除，无法再找回。

## 完整性检查

`serve` 每 30 天（`[integrity] interval`）检查一遍所有切片消息是否还在。`gramdav check` 立即检查一次：`serve` 在运行时由它执行，命令等待结果；`serve` 停止时命令自己连接 Worker 检查。`gramdav damaged` 列出受损文件。读取受损文件会返回错误，不会返回残缺数据；受损文件只能删除后从原始来源重新上传。

## 监控

- `/healthz`：数据库能连上就返回 200，正文汇总数据库、可用 Worker 数、被停用的 Worker、备份状态和受损文件数。Docker 的健康检查用它。
- `/metrics`：Prometheus 格式的指标，包括每个 Worker 的状态、今日上传量和每日上限、上传和下载速度、限流次数和剩余等待时间、进行中的上传和暂存占用、读取延迟和重发次数、受损文件数、备份结果、每个存储频道的消息数和已用字节。

指标列表、Prometheus 配置和告警规则示例见 [metrics.md](metrics.md)。

## 升级

换上新的二进制（Docker：`docker compose build && docker compose up -d`），重启服务。`serve` 启动时自动执行数据库迁移，也可以先手动运行 `gramdav migrate`。重启会中断进行中的上传：gramDAV 清理它们的暂存和已发出的切片，rclone 重新上传整个文件。

## 已知风险

- **免费的 Worker 会被限速。** 非 Premium 的 Worker 累计上传几十 GB 后，上传和下载都可能收到 `FLOOD_PREMIUM_WAIT`，速度明显下降；Telegram 给 Premium 的提速是上传、下载各 10 倍。阈值和限速后的速度只能在实际使用中观察（指标 `gramdav_worker_flood_waits_total{kind="FLOOD_PREMIUM_WAIT"}`），导入 10–100 TB 的时间取决于此。
- **换 Worker 和多 Worker 读取都可能被 Telegram 认定为滥用。** Worker 被长时间限流时，上传和读取会换另一个 Worker 继续；开启 `[read] multi_worker` 后，一个读取同时用所有 Worker。这些客观上都是用多个 Worker 分摊限流，Worker 的 Telegram 账号可能因此被限制或封禁。`multi_worker` 默认关闭，开启前请权衡。只用自己持有的非主号做 Worker。
- 每日上限默认 100 GB 是保守猜测，Telegram 没有公布阈值。
- 单个频道 50 万条消息的上限参考 teldrive 的默认值，没有官方依据。
- 频道创建者被封后频道会怎样、跨 DC 读取，都没有实测验证。
- gramDAV 不是备份。不要让它成为不可再生数据的唯一存放处。

## 检查部署产物

自动测试只能静态检查部署产物（`go test ./deploy`）。部署后请自己确认：

- systemd：`sudo systemd-analyze verify /etc/systemd/system/gramdav.service` 没有输出；`systemctl status gramdav` 为 active；`curl -s http://127.0.0.1:8080/healthz` 第一行是 `ok`。
- Docker：`docker compose up -d` 后，`docker compose ps` 显示 gramdav 为 `healthy`（或 `docker inspect --format '{{.State.Health.Status}}' $(docker compose ps -q gramdav)`）；`docker compose stop db` 之后约一分半钟内变为 `unhealthy`，`docker compose start db` 后恢复。
- 指标：`curl -s http://127.0.0.1:8080/metrics | head`。

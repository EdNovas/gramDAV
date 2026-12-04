# 恢复元数据备份

PostgreSQL 是元数据的唯一权威，只做本地备份（ADR-0003）。存储频道里的消息不自描述，数据库和备份同时丢失时，频道中的全部内容都无法还原成文件。本文说明备份是什么、怎样恢复，以及恢复后会出现什么情况。

## 备份

- `gramdav serve` 每隔 `[backup] interval`（默认 6 小时，从目录里最新一份备份的时间算起）运行一次 `pg_dump`；`gramdav backup` 立即备份一次。
- 备份写到 `[backup] dir`，这个目录应在另一块物理盘上。gramDAV 不会自己创建它，备份盘没挂载时备份失败，不会悄悄写到系统盘。
- 文件名是 `gramdav-YYYYMMDDTHHMMSSZ.dump`，时间是备份开始时的 UTC 时间，格式是 `pg_dump` 的自定义格式（`--format=custom`）。名字带 `.partial-` 的是正在进行或中断的备份，不能用来恢复。
- 每次备份成功后，删除早于 `[backup] retention`（默认 14 天）的备份。备份失败时不删除任何旧备份。
- 备份失败时 `serve` 继续运行，日志里有 `metadata backup failed`，`/healthz` 显示 `backup: FAILED ...`，下次在一个间隔后再试。修好后可以运行 `gramdav backup` 确认。
- 备份包含整个数据库：目录树、文件与切片的对应关系、访问凭据、存储频道、Worker 会话和文件密钥。会话和文件密钥由主密钥加密，**主密钥不在备份里**。恢复时必须使用同一个主密钥文件，或者它的离线副本。

检查一份备份是否完整可读（不需要停服务）：

```sh
pg_restore --list /mnt/backup-disk/gramdav/gramdav-20261204T120000Z.dump > /dev/null && echo ok
```

更彻底的检查是定期把它恢复到一个临时数据库（步骤同下面的第 3、4 步），再删掉这个库。

## 恢复之前要知道的后果

1. **最后一次备份之后写入的文件会丢失。** 恢复后它们不在目录里；覆盖写的文件回到覆盖前的内容。这些新文件的切片仍在存储频道里，但已没有任何记录指向它们，v1 不会清理这些消息。
2. **备份之后删除或覆盖的文件会重新出现**，内容是删除或覆盖前的版本。旧内容的切片还在保留期（默认 7 天）内时，可以正常读取。
3. **恢复的备份如果早于保留期，部分记录会指向已清理的切片。** 备份之后被删除或覆盖、并且已过保留期被清理的内容，在恢复后的数据库里仍是正常文件，但它的切片消息已经不存在，这些文件就是受损文件。恢复后必须运行 `gramdav check` 找出它们（见第 7 步）。
4. 备份之后的其他变更同样回退：新增或删除的访问凭据、新登录的 Worker、新建的存储频道。备份之后才失效的 Worker 会显示为可用，`serve` 连接它时会再次把它停用。

## 恢复步骤

下面假设数据库名和角色都叫 `gramdav`，配置里的 `[database] url` 是 `postgres://gramdav@localhost/gramdav`。按实际情况替换。

1. **停止 gramDAV 和写入它的任务。**

   ```sh
   systemctl stop gramdav        # Docker：docker compose stop gramdav
   ```

   同时暂停往 gramDAV 写入的定时任务（例如从本地盘运行的 `rclone move`）。

2. **选择备份。** 通常选最新的一份：

   ```sh
   BACKUP=$(ls -1 /mnt/backup-disk/gramdav/gramdav-*.dump | tail -n 1)
   pg_restore --list "$BACKUP" > /dev/null && echo "$BACKUP"
   ```

   如果最新的备份本身有问题，按时间往前选。越旧的备份，第 1 条和第 3 条后果越严重。

3. **准备一个空数据库。** 旧库如果还在，先改名保留，不要直接删除：

   ```sh
   sudo -u postgres psql -c 'ALTER DATABASE gramdav RENAME TO gramdav_broken'
   sudo -u postgres createdb --owner=gramdav gramdav
   ```

4. **恢复。** 以 gramDAV 连接数据库时使用的角色运行，这样恢复出的表都属于它：

   ```sh
   pg_restore --dbname='postgres://gramdav@localhost/gramdav' \
     --no-owner --single-transaction --exit-on-error "$BACKUP"
   ```

   `--single-transaction` 加 `--exit-on-error` 保证要么全部恢复，要么什么都不留下。`pg_restore` 的主版本号不能低于生成备份的 `pg_dump`，最好使用同一个版本。

5. **确认主密钥。** 配置里的 `master_key_file` 必须是生成备份时使用的那个主密钥（或它的离线副本）。主密钥不对时，`serve` 会因为 Worker 会话无法解密而拒绝启动，加密的文件也无法读取。

6. **启动。**

   ```sh
   gramdav migrate               # 备份来自旧版本时补上数据库迁移；serve 启动时也会做
   systemctl start gramdav       # Docker：docker compose start gramdav
   curl -s http://127.0.0.1:8080/healthz
   ```

7. **检查切片是否都还在。** 运行完整性检查，再列出受损文件：

   ```sh
   gramdav check
   gramdav damaged
   ```

   受损文件只能从其他副本重新上传：先删除，再上传。gramDAV 不应作为不可再生数据的唯一副本。

8. **核对 Worker 和存储频道。**

   ```sh
   gramdav worker list
   gramdav channel list
   ```

   备份之后才登录的 Worker 需要重新 `gramdav worker login NAME`，然后运行 `gramdav channel sync`（以及在需要时 `gramdav channel create`）。备份之后才建的存储频道不在数据库里，里面只有第 1 条所说的、已经丢失的文件的切片。

9. **刷新客户端。** rclone 挂载的目录缓存可能还显示恢复前的目录，按部署文档刷新挂载的目录缓存。确认一切正常后，再删除第 3 步保留的旧库。

## 在 Docker 中

步骤相同。镜像里自带与数据库服务器主版本一致的 `pg_dump` 和 `pg_restore`，备份目录挂载在容器里。gramDAV 停止时，用同一个镜像单独运行 `pg_restore`，例如（服务名和挂载路径以部署文档为准）：

```sh
docker compose run --rm --entrypoint pg_restore gramdav \
  --dbname='postgres://gramdav:PASSWORD@db/gramdav' \
  --no-owner --single-transaction --exit-on-error /backups/gramdav-20261204T120000Z.dump
```

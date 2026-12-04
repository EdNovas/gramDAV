# PROTOTYPE：一次性验证代码

不是 gramDAV 的实现，得出结论后即可删除。结论记录在 `.scratch/gramdav-v1/prototype-results.md`。

## ncspike：未修改的 rclone 能否走完 Nextcloud 分块流程

不需要 Telegram 账号，数据只在内存里。

```bash
RCLONE=/path/to/rclone ncspike/run.sh
```

## tgspike：Telegram 上传和读取

需要两个测试账号，以及在 my.telegram.org 申请的 `api_id` 和 `api_hash`。在 `prototype/` 目录运行 `go run ./tgspike` 查看全部命令。

- 会话保存在 `.local/`，等同于账号的完整访问权。不要提交，也不要分享。
- 用完运行 `go run ./tgspike cleanup`，它会删除测试频道并登出两个账号。

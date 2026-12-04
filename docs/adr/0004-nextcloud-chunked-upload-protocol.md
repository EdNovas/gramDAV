# 兼容 Nextcloud 分块上传协议

gramDAV 的主要客户端是未经修改的 rclone，单文件可达 100 GB。在 rclone v1.76.0 的 WebDAV 后端中，只有 `nextcloud` 模式能在上传中途只重试失败的分块，因此 gramDAV 实现 Nextcloud 的分块上传协议和 `/dav/files/<用户>` 路径，由服务端把上传分块拼成切片。rclone 不感知切片、调度和放置。

## Considered Options

- **普通 WebDAV PUT**：实现最简单，但大文件失败时要整体重传，而且 rclone 会在失败后删除目标路径。
- **兼容 ownCloud Infinite Scale 的 tus 上传**：同样分块，但 rclone 不重试单个分块，也没有实现续传。
- **专用 rclone 后端**：能力最完整，但需要长期维护 rclone fork。

## Consequences

- rclone 每个并发上传会在内存中占用一整个上传分块，所以推荐 64 MiB，不能为了对齐切片而调大。
- 不大于上传分块的文件仍走普通 PUT，覆盖失败时 rclone 仍会删除目标路径。
- rclone 重传整个文件前会清空已传分块，所以不支持断点续传。
- rclone 只等响应头 5 分钟（默认 `--timeout`），发送 `102 Processing` 不能延长。等待 Telegram 时，MOVE 返回 423，分块 PUT 返回 503，由 rclone 重试。两者都已用 rclone v1.76.0 实测。
- 上传分块在写入暂存后就返回成功，所以 gramDAV 在上传中途崩溃时，rclone 要重传整个文件。
- `nextcloud` 模式不支持流式上传，大小未知的内容会先由 rclone 写入临时文件。

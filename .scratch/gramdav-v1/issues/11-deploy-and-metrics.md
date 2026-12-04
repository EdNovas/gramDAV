# 11 指标、部署产物与部署文档

Status: ready-for-agent
Blocked by: 07, 08, 09, 10

## 目标

管理员能在裸 Linux（systemd）或 Docker 上部署 gramDAV，照文档配置 rclone 和 mergerfs，并通过指标监控运行状态。

## 范围

### 指标接口

使用 Prometheus 文本格式，包括：

- 每个 Worker 的状态
- 今日上传量和每日上限
- 上传速度和下载速度
- 限流次数和剩余等待时间
- 进行中的上传数和暂存占用
- 读取请求的延迟和重发次数
- 受损文件数
- 最近一次备份的时间和结果
- 每个存储频道的消息数和已用字节

### 健康接口

汇总数据库状态、可用 Worker 数和备份状态。

### 部署产物

systemd 单元文件和 Dockerfile，两者使用同一个二进制。

### 部署文档

必须包含 spec“部署文档必须包含”中的各项：

- **rclone 配置**：`vendor = nextcloud`，`nextcloud_chunk_size = 64M`，`--transfers` 不超过 Worker 数。
- **rclone 挂载**：使用 `--vfs-cache-mode full`。
- **mergerfs**：
  - gramDAV 分支设为 NC，新文件先写到本地盘，再从本地分支运行 `rclone move`。
  - `rclone move` 之后刷新挂载的目录缓存。

文档还要写明：

- **TLS**：由反向代理负责。
- **备份**：主密钥另存离线副本；元数据备份放在另一块物理盘；恢复步骤（引用 10）。
- **Worker 与频道**：登录 Worker、建存储频道、新增 Worker 的步骤。
- **不支持服务端复制**：在 gramDAV 内部用 rclone 复制（如 `rclone copy gramdav:a gramdav:b`）会失败；通过挂载复制不受影响。
- **已知风险**：
  - 免费账号会被限速。
  - 换 Worker 和多 Worker 读取都可能被 Telegram 认定为滥用。

## 验收

- [ ] 指标接口暴露上述全部指标，在模拟场景下数值正确。
- [ ] Docker 镜像能启动，连上测试数据库后通过健康检查。
- [ ] systemd 单元通过 `systemd-analyze verify`。
- [ ] 部署文档覆盖上面列出的每一项。

## 参考

- spec：部署与管理、部署文档必须包含
- `prototype-results.md`

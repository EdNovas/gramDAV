# 自研，不改造现有项目

截至 2026-12-03，我们没有找到同时具备多用户账号、多频道放置、原生 WebDAV 和 PostgreSQL 的项目，因此决定自研。最接近的几个项目都要替换核心部分才能满足要求。对它们的了解来自文档和部分源码，没有实测。

## Considered Options

- **fork teldrive**：在 Bot 之间均衡，与 ADR-0001 冲突；频道写满后才切换；维护者拒绝加入 WebDAV；v2 的许可证不明确。
- **fork telecloud-go**：已有 WebDAV 和 PostgreSQL，但依赖 Bot 池，且只支持单个频道。
- **改造 free-telegram-drive**：已有多用户账号，但使用 SQLite，内容存在"收藏夹"而不是频道。

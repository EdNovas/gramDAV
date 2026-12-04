# 仅使用 Telegram 用户账号传输，不使用 Bot

Worker 只能是 Telegram 用户账号。Bot 更容易批量创建，也不涉及真实账号登录，但 [Bot 开发者条款](https://telegram.org/tos/bot-developers) 5.2(e) 把云存储站点列为禁止用途的例子，5.2(f) 禁止规避速率限制，违反时 Bot 和所属账号都可能被终止（条款核对于 2026-12-03）。

## Considered Options

- **仅 Bot**：直接触碰 5.2(e)，所属账号也可能受牵连。
- **用户账号与 Bot 混合**：同时承担两类风险。

## Consequences

- 被限制或封禁的会是真实的用户账号，而且 Telegram 会重点观察通过非官方客户端登录的账号。
- 每个 Worker 都需要用手机号交互式登录，不能只靠一个 token 接入。

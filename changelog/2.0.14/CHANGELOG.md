# IKUN2api 2.0.14

## 账号管理 · 快捷添加 Claude 账号（界面内一键导入）

- 账号管理页工具栏新增「快捷添加」：把杂乱格式的 Claude 订阅会话密钥（`sk-ant-…`）与代理链接直接粘贴（或从文件读取），界面自动识别多条并按顺序配对。
  - 支持一行一个、`key | proxy | name` 混排、逗号/分号/空格分隔、`sessionKey=`/`proxy:`/`名称:` 等标签、全角标点；独立的 `proxy:` 行会成为后续条目的默认代理；也接受 JSON 数组 `[{"session_key":"…","proxy":"…","name":"…"}]`。
  - 逐条串行执行：解析代理 → 按 `protocol+host+port+username` 复用已有代理（无则新建）→ 服务端 Chrome 指纹客户端换 token（`cookie-auth`；`setup-token` 关键词走 `/setup-token-cookie-auth`）→ 建 Anthropic OAuth 账号（绑定代理、分组、并发、优先级；TLS 指纹默认开启）。
  - 每个条目单独报告成功/失败原因；界面只显示脱敏后的密钥尾号，不显示 key 与换出的 token。
- 与上一版的导入脚本等价，但无需 Python 或命令行。

## 升级说明

- 升级前备份 PostgreSQL、配置与持久化目录。
- 无新增必填配置。Claude 订阅账号仍需使用已登录 claude.ai 的 session key（没有账密登录接口），换 token 需能经所填代理访问 claude.ai。

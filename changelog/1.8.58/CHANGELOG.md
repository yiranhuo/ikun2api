# 1.8.58

## 修复

- **`Claude 安全检查上下文包含尚未支持的结构，已停止转发` —— 客户端一升级就被打成 400**
  Claude Code 会把本地权限判断上下文放进请求体的 `safeguards`
  （`classifier_context` 里有 `live_cwd`、`home_dir`、`git_state`、`rule_roots`、
  `trusted_directories`、`chrome_navigation`、`rules`、`auto_mode` 等）。网关此前
  用**白名单**逐字段脱敏，`default` 分支直接报错：

  ```
  messages.1.content.0 … Claude 安全检查上下文包含尚未支持的结构，已停止转发；
  请更新客户端或改用本地逐次授权模式
  ```

  客户端只要新增一个字段（`future_context` 这类），整条请求就被网关 400 打回，
  用户侧表现为「升级 Claude Code 后所有请求全挂」。这条路走不通：schema 的演进
  速度永远快于网关的白名单。

  现在改为**整块丢弃**：`safeguards` 是客户端本地的权限判断上下文（工作目录、
  Git 状态、规则根、受信目录、浏览器基线），不参与上游推理的路由、计费与正文
  审计，网关既无法安全脱敏也不该转发它。于是直接把它从请求包络里摘掉，其余字段
  （`messages`、`tools`、`system`、`model`、`max_tokens` …）逐字节透传。

- **改动点**
  - `internal/service/claude_privacy_safeguards.go`：`SanitizeClaudePrivacySafeguards`
    只保留「先跑 auxiliary 清洗 → 若无 `safeguards` 直接返回 → 有则整体删除」三步。
    原先 200 余行的白名单校验（`sanitizeClaudePrivacySafeguards` / `…Safeguard` /
    `…ClassifierContext` / `…TrustedDirectories` / `…ChromeNavigation` /
    `…SafetyRules` / `claudePrivacySafety*` 一族）全部删除。
  - `internal/service/claude_privacy.go`：`claudePrivacyBodyFields` 去掉
    `"safeguards": true`（改由允许列表直接丢弃），`sanitizeClaudePrivacyBody`
    的 `case "safeguards"` 分支删除。
  - 两个错误值 `errClaudePrivacySafetyShape`、`errClaudePrivacySafetyPaths` 与
    它们对应的用户可见文案一并移除。

- **行为边界（没有放宽的部分）**
  - 请求包络仍然是**严格 JSON 对象**：非对象、重复字段（含 `\u0067` 转义出来的
    同名键）照旧 400，且错误信息里不回显任何请求内容。
  - `messages` / `tools` / `system` / `thinking` 的既有清洗逻辑完全不变；`cache_control`、
    `diagnostics`、`tool_addition` 的校验也一字未动。
  - 调试报文日志（`debugLogGatewaySnapshot`）仍然不落 `safeguards` 内容。

## 兼容

- **对上游**：带 `safeguards` 的请求从此不再携带该字段。它是客户端 `dangerous_tool_use`
  分类器的本地上下文，官方 API 不是必填字段，缺失不影响模型回复。
- **对客户端**：原先能通过的请求行为不变（只是不再转发 `safeguards`）；原先被
  400 挡住的请求现在正常放行。
- **对既有部署**：无数据库迁移、无配置项变化。旧版写入的配置无需改动。

## 测试

| 文件 | 用例 | 覆盖 |
| --- | --- | --- |
| `internal/service/claude_privacy_safeguards_test.go` | `TestClaudePrivacySafeguardsDroppedEntirely` | 对象/数组两种形态：`safeguards` 被删干净、`messages`/`tools`/`model` 逐字节不变、二次清洗幂等 |
| 同上 | `TestClaudePrivacySafeguardsNeverBlocksRequest` | 19 种畸形形状（含 `future_context` 新字段、`trusted_directories.primary`、`v:2`、重复键、非对象）全部**放行**且不泄露内容 |
| 同上 | `TestClaudePrivacySafeguardsNoopAndEarlyBoundary` | 无 `safeguards` 的报文原样返回；只有 `safeguards` 的报文清洗后为 `{}`；转义重复键仍拒绝 |
| 同上 | `TestClaudePrivacySafeguardsOnWire` | oauth / passthrough / count_tokens 三条出方向路径：线上报文不含 `PRIVATE`、无 `safeguards`、`messages` 非空 |
| 同上 | `TestClaudePrivacySafeguardsDebugLogOmitsDroppedContext` | 调试日志不落私有上下文 |
| `internal/service/claude_privacy_test.go` | `TestClaudePrivacyBodyRemovesAncillaryDataPreservesBusinessContent` | 断言从「`safeguards.enabled` 保留」改为「`safeguards` 不存在」 |
| `internal/handler/gateway_handler_claude_privacy_test.go` | `TestClaudePrivacySafeguardsFailOpenAtGatewayBoundary` | 原「必须 400」的四个变体改为「必须放行且不泄露 `PRIVATE_PROJECT`」 |

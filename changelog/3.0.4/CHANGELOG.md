# IKUN2api 3.0.4

## Claude OAuth 普通 429 滚动冷却改为默认关闭

- **行为变更**：上游 3.0.2 带来的「5 分钟窗口内第 2 次普通 429 → 冷却 5 分钟」滚动防护现在默认**不启用**。默认情况下，普通 429（非 5h/7d 窗口耗尽、非 Fable 窗口/credits、非 5 小时/7 天聚合额度）只按上游 `retry-after` 冷却；上游未给该响应头时走全局 429 兜底（默认 5 秒，`429_fallback`），不计数、不延长账号冷却。
- **仍始终生效的防护**（与开关无关）：5 小时 / 7 天窗口耗尽按上游重置时间处理、Fable 5.1 credits 需求暂停该模型 30 分钟、Fable 专属窗口与 credits、管理员配置的临时不可调度规则。
- **开启方式**：在管理端账号「速率与配额」的 Claude 防护区域打开「普通 429 滚动冷却」开关，或直接在账号 `extra` 写 `claude_429_cooldown_enabled: true`。开关开启后才会写入/显示 `claude_429_threshold`（默认 2，1–10）、`claude_429_window_minutes`（默认 5，1–60）、`claude_429_cooldown_minutes`（默认 5，1–120），并沿用原有的阈值触发逻辑。关闭时保存会移除上述四个 `extra` 键，避免留下不生效的配置；「恢复建议值」按钮只重置数值，不改变开关本身。
- **后端实现**（`internal/service/claude_oauth_protection.go`）：`claude429Policy` 增加 `enabled`，由 `resolveAccountExtraBool(account.Extra, "claude_429_cooldown_enabled")` 读取（缺省 `false`，支持 `true` / `"true"`）；`handleClaudeOAuth429` 中普通 429 分支改为 `else if claudeGenericRateLimit(body) && claude429Settings(account).enabled`。
- **管理接口**：`GET /api/v1/admin/accounts/:id/claude-rate-limit-settings` 返回的 `ClaudeOAuthProtectionSettings` 新增 `rolling_cooldown_enabled` 字段；管理助理的 `admin_account_claude_oauth_protection` 投影同步透出该字段（只读投影，无数据变更）。
- **前端**：`claudeRateControls.ts` 的 `readClaudeRateControls` / `writeClaudeRateControls` 增加 `rolling` 字段（读写 `claude_429_cooldown_enabled`，未开启时不落库三个数值键）；`ClaudeRateControls.vue` 把原「普通 429 冷却」块改为带开关的设置行，关闭时只显示说明文案与开关，开启时才展示三个数值输入、摘要与「恢复建议值」。

## 测试

- 后端：`CGO_ENABLED=0 go test -tags unit ./internal/service/ -run 'TestClaudeOAuth' -count=1` 通过（`TestClaudeOAuth429RollingCooldown` 覆盖：默认关闭时重复普通 429 只得到 5 秒兜底冷却且不计数、上游 retry-after 优先生效、开关开启后阈值触发 5 分钟冷却、自定义窗口/阈值/冷却、越界值夹取、settings 返回值）；`./internal/adminassistant/` 与 `./internal/agenttools/` 通过。
- 前端：`vitest run` 覆盖 `EditAccountModal.spec.ts`（111）与 `CreateAccountModal.spec.ts`（81）共 192 项通过，新增「默认关闭、开启后才保存计数参数」「关闭时移除计数参数」两个用例；`localeKeyCompleteness.spec.ts` 5 项通过；改动文件 `eslint` 无报错。

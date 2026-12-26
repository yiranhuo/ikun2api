# IKUN2API 3.0.8

## 前端恢复为 v1.8.58 原版（撤销上游 2.0.10 前端），并保留我方 Claude / CRAG 功能

本版把管理面前端整体恢复到 v1.8.58（`a234ba650`）的原版界面，撤销 2026-12-21 手工合入上游 2.0.10（`a5dc28551`）时带进来的上游前端重构；同时在这套原版界面上重新接入我方此前新增的三个功能面：槽内核页（Slot Kernel）、Claude 快速导入、Claude 限流与「普通 429 滚动冷却」开关。

### 为什么做

- v1.8.58 之后，`main` 上被手工合入了上游 1812095643/ikun2api 2.0.10 的前端（1282 文件、+94747/−84983），界面与导航被替换成上游风格（新增 Ant Design Vue / 账户抽屉等）。
- 该合入并非 GitHub Actions 自动同步所致（`sync-upstream.yml` 在 12-07 起一直处于冲突→开 issue 的人工合并路径），因此本版以 v1.8.58 为前端基线恢复原界面，不再跟随上游 UI。

### 前端恢复

- `frontend/` 全目录回退到 `v1.8.58`（1690 文件）：还原导航（仪表盘/账号与分组/渠道管理/用户与下游/订单管理/业务管理/邀请返利/运维与诊断/安全审计/站点运营/使用记录/系统设置/我的账户）、`EditAccountModal` / `CreateAccountModal` 原有手写样式、`ImageStudio` 等页面。
- 移除上游 2.0.10 前端引入的依赖面（`ant-design-vue`、`@ant-design/icons-vue` 等）与页面；`frontend/package.json`、`frontend/pnpm-lock.yaml` 回到 v1.8.58 版本（`pnpm@9 install --frozen-lockfile` 可复现）。
- 本版不含任何 `ant-design-vue` / `AccountDrawer` 依赖代码。

### 在 v1.8.58 界面上重新接入的我方功能

- **槽内核页（Slot Kernel）**：`frontend/src/views/admin/SlotKernelView.vue`（无 Ant Design，纯手写标签样式）、`frontend/src/api/admin/slotKernel.ts`、`i18n/locales/{zh,en}/admin/slotKernel.ts`；侧栏「渠道管理」分组下新增「槽内核」入口（`AppSidebar.vue`），`config/menuPages.ts` 与 `router/index.ts` 新增路由 `/admin/slot-kernel`。页面功能与此前一致：概览、槽列表、配置 YAML 校验/应用/回滚、版本 pin、wire 采样、TelemetryGate 阻断记录、探测。
- **Claude 快速导入**：`ClaudeQuickImportModal.vue` 改用 v1.8.58 的 `BaseDialog` + 原生表单控件；账号页 `AccountTableActions.vue` 新增「快速导入」按钮、`AccountsView.vue` 接线；`utils/claudeQuickImport.ts` 解析逻辑不变；`i18n/locales/{zh,en}/admin/accounts.ts` 补回 `quickImport` 文案（占位符中的 `@` 按 vue-i18n 语法写成 `{'@'}`）。
- **Claude 限流控制 / 普通 429 滚动冷却**：`ClaudeRateControls.vue`（纯手写开关与输入，无 Ant Design）已接入 `EditAccountModal.vue` / `CreateAccountModal.vue` 替换原 RPM Limit 块，并保留「用户消息限速模式」独立卡片；`claudeRateControls.ts`、`useClaudeSessionLimit.ts` 不变；`i18n/locales/{zh,en}/admin/accounts.ts` 补回 `quotaControl.claudeProtection.*` 文案。
  - 语义与 v3.0.4 一致：普通 429 滚动冷却默认关闭（`extra.claude_429_cooldown_enabled` 才计数），关闭时按上游 `retry-after` 或 5 秒兜底。
- 新增/保留的测试：`SlotKernelView.spec.ts`（8）、`claudeQuickImport.spec.ts`（13）、`ClaudeQuickImportModal.spec.ts`（4，改写为 v1.8.58 版无 ant 依赖）。

### CRAG 隐藏注入修正（后端）

- `backend/internal/cragkernel/persona_hide.go`：`ResolveCragPersonaHideForTurn` 现在按 `kernel.go` 的方式把 `settings.Crag.Timezone` / `Locale` 填进 `EnvContext`，隐藏计划估算的 `<env>` 块与真实注入逐字一致（此前固定按 UTC / 无 Locale 估算，导致响应里回显的注入环境块不被遮罩、输入 token 扣减少算 7 个）。
- 新增 `backend/internal/cragkernel/persona_hide_test.go`（3 个顶层测试，含 7 个子测试）：真实 env 块必须进入 mask targets、旧 UTC 版不在 targets、流式/非流式响应抹除、`Plan.InputHide = Σ EstimatePersonaHideTokens(injected)`；阴性对照（回退修复）时 3 个测试均失败。
- 验证：`go build ./...`；`go test ./internal/cragkernel/ ./internal/personamask/` ok；`go test -tags unit ./internal/service/ -run 'TestForwardViaCrag'` 27 个顶层 PASS。

### 测试与构建（本机实跑）

- 前端：`vue-tsc --noEmit` 0 错误；`npx -y pnpm@9 run build`（studio + i18n 完整性 + vue-tsc + vite）成功；`python3 scripts/release/test_frontend.py` OK；`python3 scripts/release/verify_frontend.py` 通过（index.html sha256 `8b838b30cd5ca332206272eb5d716a2530267cd306fa09d91984e2e7e5e0e901`，image-studio/index.html sha256 `f1d79d9284f3d76857fa2cf8a42d6c3f6881b2318fd8870ef4b9a3769f1e908a`）。
- 前端 release.yml 主批次 17 文件 135 测试通过；`CreateAccountModal.spec.ts` 61、`EditAccountModal.spec.ts` 76、`menuPages.spec.ts` 4 通过；全量 vitest 475 文件/3731 测试通过，余 5 个失败为 v1.8.58 原仓库自带（未在本版改动范围内，确认与本次 diff 无关：`AdminAccessKeysSettings.i18n`、`channel-monitor-v2/designSystem.structure`、`openaiFastPolicyLocales`、`platformFilterCatalogUsage`，以及 `localesMessageCompile` 的 6 条 quickImport 占位符错误已修复）。
- 后端：`go build ./...` 通过；隐藏注入修复见上。

### 未包含

- OAuth 页面内嵌浏览器（仍暂缓）。
- 上游 2.0.10 及以上版本的任何 UI/功能。

# IKUN2API 3.0.12

修掉 3.0.10 风险控制上线后导致「一个用户累计成功 16 次请求就永久 429」的并发名额泄漏，并把三项按量限流（RPM / 并发 / 重复刷量）改为默认关闭、显式配置才启用的 opt-in 语义。同时合入此前未发布的槽内核控制台 G13 队列/单轮超时输入。

## 修复：风险控制并发名额只加不减 → 永久 429 `concurrency_limit_exceeded`

- 根因：`backend/internal/handler/gateway_handler.go` 的 `Messages` 在 `applyRiskGate` 放行后没有调用返回的 `Release` 钩子（`RiskDecision.Release` 注释要求 handler `defer` 调用）。`internal/service/risk_guard.go` 的 `decide()` 每次放行 `s.conc[principal]++`，只增不减，累计到 `max_concurrency`（默认 16）后该 principal 的每个请求都被 429，直到进程重启。实测 43 上 `user:1`（key 422）在 17:16 开启正式模式后成功 16 次，随后 45 条 `concurrency` block、0 次成功；16 条成功请求的真实同时在飞峰值只有 3。
- 修复：`Messages` 放行路径 `defer riskRelease()`，请求结束即释放名额；被拦截分支保持不变（仍调用 `Release`）。新增回归测试 `backend/internal/handler/gateway_risk_release_test.go`：`max_concurrency=1` 下连续 3 次请求全部 200；去掉修复时第 2 次即 429。

## 变更：RPM / 最大并发 / 重复次数上限改为默认关闭、0 = 不限制

- `DefaultRiskControlConfig()`：`MaxRPM: 120 → 0`、`MaxConcurrency: 16 → 0`、`DuplicateMaxRepeats: 5 → 0`。
- `Normalize()`：三项不再把 `<=0` 回填为非零默认值；`0` 或负数都归一为 `0`（不限制）。`mergeRiskConfig()` 同样直接采信存储里的 `0`，管理员把限制关掉后重启不会被默认值复活。正数照旧生效（opt-in）。
- 风控的规则类功能（硬规则、拒答守卫、封禁阶梯、上游 400 分类）未改动，仍默认 `shadow_mode=true` 只记录不拦截；本次仅取消用户可见的按量限流默认值。
- 前端 `RiskAuditView.vue` 的 `defaultPolicy()` 同步改为 0，i18n zh/en 三个字段标注「0 = 不限制 / 0 = unlimited」，测试 fixture 同步更新。
- 新增 `backend/internal/service/risk_defaults_test.go`：默认值为 0、Normalize 保留 0、负数归一为 0、显式正数保留、mergeRiskConfig 保留存储的 0 与正数。

## 一并合入：槽内核控制台 G13 队列/单轮超时

- `SlotKernelView.vue` 快速配置新增 `queue_timeout_seconds`、`turn_timeout_seconds` 两个输入（`quick-queue-timeout` / `quick-turn-timeout`），i18n zh/en 新增说明，`api/admin/slotKernel.ts` 的 console config 类型补字段，`SlotKernelView.spec.ts` 新增 G13 用例。

## 测了什么

- `CGO_ENABLED=0 go build ./...` 通过；`CGO_ENABLED=0 go vet -tags unit ./internal/service/ ./internal/handler/ ./internal/handler/admin/` 无输出；`gofmt -l internal/` 无输出。
- `CGO_ENABLED=0 go test -tags unit ./internal/service/ -run 'TestRiskGuard|TestRiskRules|TestRiskControlDefaultsDisableVolumeLimits|TestRiskControlStoredZeroLimitsSurviveMerge'` 通过。
- `CGO_ENABLED=0 go test -tags unit ./internal/handler/ -run 'Risk'` 通过；`./internal/handler/admin/ -run 'TestRiskAudit'` 通过。
- 前端 `npx vitest run RiskAuditView.spec.ts SlotKernelView.spec.ts` 21 个用例全过。

## 线上临时处置（已做，非本次构建内容）

12-27 17:16 之前是 shadow 模式；本次事故后已通过管理接口把 43 上 `risk_control_policy.shadow_mode` 置回 `true`（只记录不拦截），实测同一把 key 连续 3 次 `/v1/messages` 均 200。本版部署后默认即不会再因这三项限流拦人。

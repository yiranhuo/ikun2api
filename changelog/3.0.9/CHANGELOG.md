# IKUN2API 3.0.9

## 槽内核页重做为产品化监控台（CRAG 可见化）

旧版槽内核页只读 `slotkernel` 的常驻槽表（M1 路径），而线上走的是 **CRAG 逐轮内核**（每个请求起一个独立 Claude Code CLI 进程），不注册进 `slots` 表，因此页面看起来全空、看不到「哪个账号正在跑、走了 CRAG 没有、用了哪个代理、消耗多少」。本版把这一页改成以**可调度账号（通道）**为中心的监控台。

### 后端

- **`cragkernel.Kernel` 新增工作量统计**（`backend/internal/cragkernel/workload.go`）：`Workload()` 返回实时活跃轮数、总上限/单账号上限、待回传 handoff 数，以及按账号的 `turns_started / turns_ok / turns_failed / last_turn_at / last_error / last_duration_ms`；`acquireTurn` 记开始，`Submit` 两条路径（续接轮/普通轮）结束时记结果。所有字段 nil 安全（单测里直接构造的 `Kernel` 也能用）。
- **`Ledger.PendingByAccount()` / `PendingTotal()`**：未认领的 handoff（排除已 `Consumed` 与 `InFlight`）按上游账号计数，同一条 handoff 带多个 tool_use 只算一条。
- **`GatewayService.CragWorkload()`**：不触发内核创建，内核未初始化时返回空快照。
- **`SlotKernelService.RequestsByOutcome()`**：按 ok/error/timeout/canceled 回来的请求计数（`RequestsTotal()` 保持不变）。
- **新端点 `GET /api/v1/admin/slot-kernel/console?hours=24`**（`backend/internal/handler/admin/slot_kernel_console.go`），需要管理员权限，返回：
  - `runtime`：实时活跃轮数、并发上限、待回传 handoff、请求总数、重启数、遥测拦截数、漂移分数/告警；
  - `summary`：通道总数/走 CRAG 数/走 HTTP 数/未启用数/就绪数/异常数，窗口内请求数、input/output/cache token、成本、活跃轮数；
  - `config`：enabled、crag.enabled、persona_preset、default_mode、并发上限、强制绑定代理、遥测拦截、HTTP 回退开关与触发条件、时区/语言/工作目录/工具模式、CLI 路径、版本、固定版本与比例、配置 revision、按结果分布；
  - `channels[]`：**每个** Anthropic OAuth/setup-token 未删除账号一行 —— 名称、邮箱、状态、可调度、错误信息、最近使用时间、分组、绑定代理（名称/协议/host/port/状态）、**路由判定**（`crag` / `slot` / `http` / `disabled`，以及原因码 `crag_enabled` / `global_disabled` / `account_forced_http` / `default_mode_http` / `legacy_slot` / `invalid_account_override`）、最近模型、实时并发 `active_turns / max_turns`、`turns_ok/failed`、待回传数、最近错误与耗时、窗口内 usage_logs 聚合（请求数、input/output/cache token、成本、平均总耗时、平均首字延迟、最近请求时间、最近模型）、以及提示性告警（`no_bound_proxy` / `proxy_not_active` / `account_<status>` / `unschedulable`）。
  - 路由判定与 `trySlotForward` 的账号级选择逐条对齐；窗口上限 168 小时；`hours` 默认 24。
- **接线**：`SlotKernelHandler` 增加 `gateway *service.GatewayService` 字段与 `SetGateway()`（构造器签名不变，既有测试无需改参数）；`cmd/server/wire_gen.go` 在构造后注入；`internal/server/routes/admin_slot_kernel.go` 注册 `/console`。

### 前端（`frontend/src/views/admin/SlotKernelView.vue` 重写）

- **顶部状态条**：启用徽章、CRAG 徽章、当前版本、固定版本+比例、配置 revision、实时并发与待回传数；自动刷新（10s）与手动刷新保留。
- **KPI 卡（6 张）**：可调度通道数/就绪数、漂移分数（告警态描红）、请求总数（窗口内次数）、Token 消耗（in/out/cache 分项）、用量成本（+就绪率）、运维指标（重启数 + 遥测拦截数）。
- **上游账号与通道表**（页面主体）：账号（名/#id/邮箱/分组标签）、状态+可调度+错误、路由徽章+原因码+告警、模型、实时并发/成功失败/待回传、出口代理徽章+名称+地址、窗口内请求数、token 分项、成本、平均耗时/首字延迟、最近请求时间；带统计窗口切换（1h/6h/24h/72h/7d）。
- **常用配置表单**（改完点保存，`updateSettings` 带 `if_match` 乐观锁，冲突自动重载）：启用槽内核、启用 CRAG、注入预设、默认模式、总并发上限、单账号上限、强制绑定出口代理、遥测出口拦截、允许 HTTP 回退、时区、语言环境、工作目录、原生工具模式、CLI 路径；显示是否有未保存修改，可一键重置。
- **高级设置折叠区**：保留并收纳了原页面的全部能力 —— 常驻槽列表与 start/stop/restart/drain、抓包采样、遥测拦截明细、YAML 校验/应用/重载/导出/导入/回滚、JSON 视图、版本固定、探测；保留原 `data-testid`（`validate-btn`、`apply-btn`、`pin-version`、`probe-btn`、`auto-refresh-toggle` 等）。
- API 客户端补齐 `SlotKernelCrag.timezone/locale`、`SlotKernelOverview.requests_total` 改为 number 并新增 `requests_by_outcome`、新增 `SlotKernelConsole*` 类型与 `getConsole(hours)`。
- i18n 中英文新增 `admin.slotKernel.console.*` 全部键（标题/列头/告警/配置项提示）。

### 测试

- `backend/internal/cragkernel/workload_test.go`：4 个新测试（活跃/完成计数与错误、单账号上限、nil 安全、Ledger 待回传去重与认领后归零），全绿。
- `backend/internal/handler/admin/slot_kernel_console_test.go`：路由判定 5 子例 + sqlmock 四查询聚合测试（账号/代理/分组/usage/最近模型），全绿。
- 既有 `slot_kernel_handler_test.go`、`slotkernel` 全量通过；`CGO_ENABLED=0 go build ./...`、`go vet` 通过。
- 前端：`SlotKernelView.spec.ts` 11 tests 全过（新增通道表渲染、常用配置保存携带 if_match 等用例）；`vue-tsc --noEmit` 0 错误；`pnpm build`（含 check:i18n、image-studio）成功；`scripts/release/test_frontend.py` 5 tests OK；`verify_frontend.py` 通过。

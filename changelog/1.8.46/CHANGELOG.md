# 1.8.46

## 新增

### `billing.allow_negative_balance` 开关：欠费不再本地拦截请求

默认 `false`，保持原有行为。打开后，余额为 0 或负数的用户不再被网关本地
拦成 `403 billing_error`，请求照常转发到上游，费用继续记在用户账上
（余额可能继续变负），由运营侧事后结算。

关闭的拦截点共四处，全部改为受该开关控制：

| 位置 | 原行为 | 打开后 |
|---|---|---|
| `billing_cache_service.balanceBelowEligibilityThreshold` | `balance <= 0` 直接拒绝 | 放行 |
| `billing_cache_service.ReserveFixedCharge` | `balance < amount` 拒绝 | 放行（打日志） |
| `billing_inflight_reservation.reserveInflight` | `!allowed` 返回 `ErrInsufficientBalance` | 放行且不登记预留（打日志） |
| `gateway_inflight_reservation`（无法定价 + `fail_closed_on_unpriced`） | 保持原样 | 保持原样 |

保留不变的行为：

- `minimum_balance_reserve` 对「正余额但低于下限」的保守判定仍然生效
- `fail_closed_on_unpriced` 语义不变
- Redis 故障、缓存不支持等 fail-open 分支语义不变

## 背景

线上一段时间内出现大量 `403 INSUFFICIENT_BALANCE`，其中包含两类完全不同的
情况，共用一个错误对象导致无法区分：

1. 用户余额真的为 0 或负数
2. 用户余额充足（实测 220 USD），但并发时在途预留合计（215 USD）把
   `balance - inflight < estimate` 判成欠费

第 2 类的根因是估算拿 `max_tokens` 当满额花费（`tokenCounts`），
Claude Code 常见 `max_tokens=64000` 会估出约 9 USD/请求。
本次不改估算口径，只提供一个「一律不拦」的总开关，让运营侧按需选择。

## 验证

- `go build ./...` 通过
- 新增 `zz_allow_negative_balance_test.go`，三组用例覆盖
  默认拒绝、开关放行、nil 配置安全
- 默认配置下所有既有行为逐项不变（开关为 `false` 时短路内层判断）

## 补：把新增行为全部搬上面板

本轮把「网关自己加的能力」逐个补了开关，遵循一条原则：**任何会改写请求体或
响应体的行为，都必须能在管理面板单独关掉**，不能只靠改代码或改库。

### Gateway Fidelity 卡片新增三个仿真开关

| 字段 | 默认 | 关掉后 |
|---|---|---|
| `compaction_emulation` | 开 | `context_management` 压缩编辑原样透传给上游，网关不再折叠历史、不再回写 compaction 块 |
| `thinking_binding_emulation` | 开 | `block_binding=drop_block` 原样透传，网关不再丢历史 thinking 块、不再补 `input_transformations` 回执 |
| `prewarm_emulation` | 开 | `max_tokens=0` 原样发上游，客户端拿到上游的真实（通常不符合官方 prewarm 语义的）响应 |

三个开关都只在客户端显式声明了对应意图时才生效（`context_management.edits` /
`block_binding` / `max_tokens=0`），普通请求不受影响。缺字段的老配置回填为开。

### 主动换签引擎卡片新增一个开关

| 字段 | 默认 | 关掉后 |
|---|---|---|
| `bind_thinking_content` | 开 | 只按签名换回真签名，不校验思考正文是否被替换 |

官方对「换正文」不报错，这条属于网关自加的防伪。客户端会自行改写历史思考
正文时（本地裁剪/重排）开着会误伤。

### 开关快照通过 gin.Context 传递

三个仿真的调用点分散在 passthrough、`buildUpstreamRequest`、count_tokens 三条
链路里，统一在 `applyGatewayFidelityRequestRewrites` 解析一次写进 ctx，后续
调用点只读 ctx。**没有写入过快照时一律返回「开」**——直接调
`buildUpstreamRequest` 的旧路径不经过入口函数，缺省关闭会让仿真静默失效。


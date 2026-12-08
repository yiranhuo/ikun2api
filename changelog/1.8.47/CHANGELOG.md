# 1.8.47

## 变更

### 在途预留默认关闭：余额充足时不再被并发在途合计拦成 403

`billing.inflight_reservation.enabled` 的默认值从 `true` 改为 `false`。

**为什么改**：这个机制的估算口径是「输入 token 数 + 输出单价 × max_tokens」，
而输出按 `max_tokens` **满额**计。Claude Code 的请求常见 `max_tokens=32000`
或 `64000`，单请求预估就是 8~9 美元。于是出现这样的拒绝：

```
inflight reservation rejected: user=152 balance=220.11 inflight=215.43 estimate=8.94
```

用户账户里还有 220 美元，只是同时挂了 19 个请求，在途合计 215，第 20 个就被
判「余额不足」回 `403 {"error":{"type":"billing_error","message":"insufficient balance"}}`。
实测 3 分钟内 2910 次成功请求、561 次这种拒绝（约 16%）。

**关闭后的行为**：

| 场景 | 关闭后 | 打开时 |
|---|---|---|
| 余额 220，19 个在途，第 20 个请求 | **放行** | 403 |
| 余额 ≤ 0（真欠费） | **仍然 403** | 仍然 403 |
| 余额 0.0000005（低于 minimum_balance_reserve） | 仍然 403 | 仍然 403 |

真欠费闸门 `balanceBelowEligibilityThreshold` 独立于在途预留，不受这个开关影响。

**谁需要打开**：同一条线路可能有大量并发、且担心「多个请求在预检时看到同一份
余额而集体透支」的场景，可以显式打开。

```yaml
billing:
  inflight_reservation:
    enabled: true    # 默认 false
```

## 说明

1.8.46 里那个 `billing.allow_negative_balance` 开关已移除 —— 它会让真欠费用户
也放行（余额继续变负），语义与「有钱就不该 403」相反。只保留在途预留这一个开关。

## 附带

1.8.46 加的四个面板开关（`compaction_emulation` / `thinking_binding_emulation` /
`prewarm_emulation` / `bind_thinking_content`）保持不变。

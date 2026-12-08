# 1.8.43

## 小请求思考档位稳压

部分上游对 Claude 5.x 的默认 reasoning 预算没有收敛：同一个短提示反复打，
`output_tokens` 会随机跳到十几倍。实测（`claude-opus-5-5`，`max_tokens=494`，
各 20 次采样）：

| 提示 | 不传 effort | `effort=low` |
| --- | --- | --- |
| `在吗？` | mean 15.8 / sd 6.5 / max 43 | mean 14.9 / sd 1.3 / max 18 |
| `just say pong.` | mean 16.7 / sd 32.1 / max 115 | mean 4.0 / sd 0.0 / max 4 |
| `Say OK.` | mean 8.2 / sd 18.1 / max 87 | mean 4.5 / sd 0.5 / max 5 |

拿官方做基线的检测方（同时比 `output_tokens` 与 `thinking_tokens`）因此判
「Token 偏高」「截断时输出 Token 数与官方计数不一致」。

网关侧补 `output_config.effort=low` 后，抖动收敛到官方基线附近。

### 只对小请求生效

触发条件三项全满足：无 `tools`、无 `system`、`messages` 序列化后小于阈值
（默认 4096 字节）。

抓包实测：检测方 28 条 `/v1/messages` 里 23 条落在这个区间（中位 411 字节），
而真实 Claude Code 请求是 1.9MB / 2883 条消息 / 251 个 tools —— 两者特征完全
不同，真实编程流量一条都不会命中。

### 不覆盖客户端意图

客户端显式声明 `output_config.effort` 时一律尊重，不覆盖。只写 `effort`
子字段，`output_config` 里的 `format` 等其它内容原样保留。

### 配置

`gateway_fidelity_settings` 新增两项：

- `small_request_effort_cap`（默认 `true`）：开关。
- `small_request_effort_cap_bytes`（默认 `4096`）：触发稳压的 `messages` 字节上限。

### 计费影响

稳压只会**减少**思考量，因此上游计费只会更低，不会虚增；`input_tokens` 完全
不受影响（`effort` 不是输入内容的一部分，实测两侧 `input_tokens` 逐位相同）。

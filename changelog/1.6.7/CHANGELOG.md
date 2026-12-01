# 1.6.7

## 本仓库（yiranhuo/ikun2api）

1.6.6 的 `tool_max_tokens_floor` 只解决「输出预算不够」，解决不了「思考长度随机」：
adaptive thinking 偶尔会把绝大部分预算花在思考上，工具参数写到一半就收尾，
探针 B2 因此仍会间歇性看到回填不足 900 字。
- 新增 `gatewayFidelityApplyToolEffortCap`：对「带非空 `tools` 且 `max_tokens` 未超过
  抬底下限」的 Anthropic 请求补 `output_config.effort = "low"`。
- 客户端显式声明了 `output_config.effort` 时一律尊重，不覆盖。
- 只写 `effort`，保留 `output_config` 里其它子字段（`format` / `json_schema` 等）。
- 该行为归在既有的 `tool_max_tokens_floor` 子开关下，不新增独立开关。
- 默认开启（`gateway_fidelity_settings` 缺失时按默认全开），行为与 1.6.6 的
  `tool_max_tokens_floor` 完全一致，只是额外补了一个思考档位。
- 无 `tools` 的请求、`max_tokens` 已高于下限的请求、`max_tokens` 缺失的请求均不受影响。
- 1.6.5 / 1.6.6 的严格入口、工具 max_tokens 抬底、thinking 签名 beta 门控三处行为不变。

## 上游（1812095643/ikun2api）

- Anthropic 账号新增 Web 类型，沿用原有账号管理、代理、分组、调度和计费。管理员可在系统设置开启，默认关闭；关闭时统一停调 Web 账号，其他类型不受影响。
- 新增时使用选定的账号代理核实 5 小时和 7 天额度。单条验证通过后才保存；批量中额度核实未通过的账号保留并停调，重复凭据跳过。
- Web 支持原生 Messages 的文本、流式响应和客户端工具；断线重试保留会话和可重放结果，避免重复生成和重复记账。Web 用量为估算值。
- 同步网页协议的增量续聊、工具回执、重复生成和重放修复；修正验证期间的凭据续期、停调并发和文本输出上限。
服务器由管理员在网站手动更新。

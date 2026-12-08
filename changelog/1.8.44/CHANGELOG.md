# 1.8.44

## 小请求思考档位稳压：补管理界面

1.8.43 只做了后端开关，面板上无法开启/关闭。本版补齐：

- `gateway_fidelity_settings.small_request_effort_cap`（布尔，默认 `true`）：开关。
- `gateway_fidelity_settings.small_request_effort_cap_bytes`（整数，默认 `4096`）：触发稳压的 `messages` 字节阈值，仅在开关打开时可编辑。

位置：管理后台 → 设置 → 网关保真度 → 「小请求思考档位稳压」，紧接在
「count_tokens 端点借道补偿」下方。

关掉后网关完全不改写请求体的 `output_config`，行为回到 1.8.42。

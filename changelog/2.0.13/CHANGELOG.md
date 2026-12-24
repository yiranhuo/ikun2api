# IKUN2api 2.0.13

## 隐藏注入默认开启

- `crag.usage_passthrough_presets` 缺省不再表示关闭：只要槽内核设置启用了 crag（`crag.enabled=true`），未在该表里显式写 `false` 的预设（`official_full` 等）默认对第三方调用方隐藏注入——响应/SSE/thinking 中的注入 persona 文本被精确擦除，`usage` 与 `usage_logs` 扣减注入 persona 估算 token（含 cache 桶）。
- 仍可逐预设关闭：`crag.usage_passthrough_presets={"official_full": false}` 回到原样透传。
- 官方 Claude Code 客户端形态请求继续豁免（不扣不擦）。
- 修复：隐藏注入开启时，进程启动前的校验/容量错误（409/410/502/503）被提前 flush 成 200 的回归——现在只在真正写出过 SSE 字节后才 flush 遮罩器，错误路径仍走 `writeCragError` 的原始 HTTP 状态码。

## 升级说明

- 升级前备份 PostgreSQL、配置与持久化目录。
- 无需新增配置；已配置 `crag.enabled=true` 的网关闭没保存过 `usage_passthrough_presets` 的，升级后即默认隐藏。若要保留旧行为（原样透传），显式设置 `crag.usage_passthrough_presets={"official_full": false}`。
- 边界不变：擦除是精确字符串匹配（模型改写/复述身份不会被擦）；usage 扣减是估算；上游收到的仍是原生 CC 请求；`usage_passthrough_presets` 对 M1 槽路径（`crag.enabled=false`）不生效。

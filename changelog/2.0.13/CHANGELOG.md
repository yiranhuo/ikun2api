# 2.0.13

## 本仓库（yiranhuo/ikun2api）

- `crag.usage_passthrough_presets` 缺省不再表示关闭：只要槽内核设置启用了 crag（`crag.enabled=true`），未在该表里显式写 `false` 的预设（`official_full` 等）默认对第三方调用方隐藏注入——响应/SSE/thinking 中的注入 persona 文本被精确擦除，`usage` 与 `usage_logs` 扣减注入 persona 估算 token（含 cache 桶）。
- 仍可逐预设关闭：`crag.usage_passthrough_presets={"official_full": false}` 回到原样透传。
- 官方 Claude Code 客户端形态请求继续豁免（不扣不擦）。
- 修复：隐藏注入开启时，进程启动前的校验/容量错误（409/410/502/503）被提前 flush 成 200 的回归——现在只在真正写出过 SSE 字节后才 flush 遮罩器，错误路径仍走 `writeCragError` 的原始 HTTP 状态码。
- 升级前备份 PostgreSQL、配置与持久化目录。
- 无需新增配置；已配置 `crag.enabled=true` 的网关闭没保存过 `usage_passthrough_presets` 的，升级后即默认隐藏。若要保留旧行为（原样透传），显式设置 `crag.usage_passthrough_presets={"official_full": false}`。
- 边界不变：擦除是精确字符串匹配（模型改写/复述身份不会被擦）；usage 扣减是估算；上游收到的仍是原生 CC 请求；`usage_passthrough_presets` 对 M1 槽路径（`crag.enabled=false`）不生效。

## 上游（1812095643/ikun2api）

- 恢复全站聚光灯式新手引导，按可见菜单生成步骤。可以从任意页面开始，或从账户菜单重播。
- 创建和编辑 API 密钥时直接选择厂商、分组并核对可用模型，支持搜索、管理员自定义推荐标签与智能路由。
- 接入助手复用密钥向导，支持按站点配置客户端及通过 CC Switch、Magpie 导入。
- 模型元数据页面支持设置系统默认计费价，保存前需确认。保留渠道、分组已有的独立定价。
- 更新国产及海外模型资料和默认价格，补充长上下文、缓存及部分模型的峰谷计费。国产模型按人民币报价的数值设置美元计费单价，不作汇率换算。
- 千问账号补齐请求透传、上游模型同步和倍率配置。邀请返利区分首充与续充结算。
- 运维中心新增磁盘空间、网络带宽及进出流量统计。缺少采样数据的时段不按零流量处理。
- AI 助理支持在系统设置中启停内置模式，扩充管理工具和工单图片处理能力，独立 Worker 仍可选用。
- 优化邮件模板，使用站点 Logo 和用户昵称，适配明暗主题，保留已有自定义模板。
- 本版含数据库迁移。升级前请备份 PostgreSQL、配置和持久化数据目录；使用 AI 助理的站点请一并保留其本地数据库。
- 使用系统默认价格的站点，请在升级前核对新价及倍率，升级后在「渠道管理 → 模型元数据」确认实际设置。

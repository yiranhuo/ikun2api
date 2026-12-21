# 1.8.9

## 本仓库（yiranhuo/ikun2api）

此前换签是全局开关 —— 打开后所有 Anthropic 流量都换签，关掉就全都不换。
实际运营里常见的诉求是「只让某个分组的用户拿到现签签名，其余分组保持上游原样」，
用全局开关做不到。
本次给换签引擎加上 **分组白名单**：
- 白名单**留空 = 全部分组生效**（与改动前行为完全一致，默认不改变任何既有部署）。
- 白名单非空时，只有请求实际落在选中分组里的流量才换签，其余分组原样透传。
判定读的是认证中间件写进 ctx 的 `*Group`（`ctx.Value(ctxkey.Group)`），
而不是账号属性。所以同一个上游账号被多个分组的 key 共用时，会被分别处理 ——
不需要给账号打标，也不需要在调度层做任何改动。
1.8.7 已经把换签接到原生转发路径，账号开不开 passthrough 都能换签。
分组白名单是在此基础上再叠一层**准入**：先看引擎开关和模式，再看请求的分组是否命中。
关掉引擎时连分组都不读，白名单不会影响任何既有配置。
管理接口 `GET/PUT /api/v1/admin/settings/thinking-signature` 新增 `group_ids` 字段：
- `PUT` 时**不传** `group_ids`：保持原值不变。
- `PUT` 时传 `[]`：清空白名单，回到「全部分组生效」。
- `PUT` 时传 `[1,3]`：只对分组 1 和 3 生效。
存储上复用既有的 `thinking_signature_engine_settings`（JSON），
**不改表结构、不做数据库迁移**，`group_ids` 缺省即视为空。
写入前统一归一化：去重、剔除小于等于 0 的 id、稳定排序，
避免面板重复勾选或传 0 让白名单意外放行。
「主动换签引擎」卡片里新增一行「生效分组」，复用既有的 `GroupSelector` 多选组件，
带搜索框与分组徽章；右上角实时显示「全部分组」或「已选 N 个分组」。
下拉数据源只取 `anthropic` 平台的分组 —— 换签只发生在 Anthropic 协议链路上，
列出其他平台的分组会误导。
- `internal/service/thinking_signature_settings.go`：
  `ThinkingSignatureEngineSettings.GroupIDs`、`normalizeThinkingSignatureGroupIDs`、
  `thinkingSignatureGroupAllowed`
- `internal/service/thinking_signature_group_scope_test.go`：4 条单测
  （白名单 6 个子例、归一化、端到端命中/未命中、引擎关闭时白名单不参与判定）
- 前端 `group_ids` 类型、`GroupSelector` 接入、中英文案各 5 条
`GetThinkingSignatureEngineSettings` 最初漏读了 `GroupIDs`（只写进 `Set`），
导致白名单写进库也不生效 —— 由单测
`TestThinkingSignatureRewriteActiveHonorsGroupWhitelist` 抓到并修复。

## 上游（1812095643/ikun2api）

- GPT 生图请求未指定尺寸时，网关默认补齐 `1024x1024` 方图；未指定质量时默认补齐 `medium`。缺失、空白或 null 参数统一处理，用户明确指定的尺寸、质量及 `auto` 保持不变。
- 默认参数覆盖图片生成、图片编辑上传、OAuth 和 Responses 生图工具，在选号前采用一致的尺寸口径；上传文件与提示词保持原样，计费仍优先按实际图片结果处理。
- Gemini、Grok 等其他厂商的图片请求不注入上述 GPT 默认值，沿用原有协议。
提供 Linux amd64、arm64 更新包及双架构容器镜像。本版本无新增数据库迁移，可在站点后台手动更新。

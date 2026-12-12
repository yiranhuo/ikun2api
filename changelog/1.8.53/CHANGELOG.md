# 1.8.53

## 新增

- **网关探针请求取证：「你是谁 / who are you」**
  当请求正文命中探针词（`你是谁` / `你是誰` / `who are you` / `whoareyou`，
  大小写不敏感、忽略空格与标点、兼容 Unicode 转义与简繁）时，把这一次请求的
  关键材料落盘到 `$DATA_DIR/capture/capture.jsonl`（默认 `./data/capture/`），
  一行一条 JSON：

  | 字段 | 内容 |
  | --- | --- |
  | `matched_by` | 命中的触发词 |
  | `client_body_bytes` | 客户端原始正文大小 |
  | `wire_body` | 实际发给上游的完整报文（模型改写、签名、mimic 之后的真实体） |
  | `upstream_status` / `upstream_headers` | 上游响应状态与关键头 |
  | `upstream_body` | 上游返回正文（流式请求按帧拼接） |
  | `usage` | `input_tokens` / `output_tokens` / `cache_creation_input_tokens` / `cache_read_input_tokens`，并给出 `cache_creation_positive` 便于快速判定上游是否补了缓存前缀 |
  | `request_id` / `upstream_request_id` / `oneapi_request_id` | 本机与上游两侧的请求标识 |
  | `account_name` / `api_key_id` / `model` / `usage_log_id` | 调度与计费归属 |
  | `usage_log_row` | 计费行快照，便于与 `usage_logs` 对账 |

  开关 `gateway.prompt_capture_enabled`（默认开启），词表
  `gateway.prompt_capture_keywords`（逗号分隔，留空用默认词表）。
  旁路只读：任何异常在内层吞掉并记日志，绝不影响主链路；单文件按 1 MiB
  （wire body）与 256 KiB（流式帧）截断，避免撑爆磁盘。


- **换签范围「清空分组 = 全站生效」的危险默认**
  `thinkingSignatureGroupAllowed` 原来把「分组白名单为空」当作全部分组生效。
  而面板上的分组选择器一旦被清空并保存，写入的就是空数组 —— 一次误操作就让
  所有分组（包括别人的分组）都变成换签流量。现在改为：**必须显式声明范围**，
  要么勾「全部分组」，要么列出分组，两者都不选 = 不换签。

  - `ThinkingSignatureEngineSettings` 新增 `AllGroups bool`（JSON `all_groups`）。
  - `thinkingSignatureGroupAllowed(ctx, allGroups, groupIDs)`：全开放行；
    否则名单为空直接返回 `false`。
  - `SetThinkingSignatureEngineSettings` 在 `AllGroups=true` 时清空 `GroupIDs`，
    避免存出「全开 + 残留名单」的组合（日后关掉全开会突然收窄，很难查）。
  - 判定入口从 1 处扩到 2 处，均在工厂/公共构造层，覆盖流式、非流式、原生三条
    出方向路径。

- **管理端接口**：`PUT /admin/settings/thinking-signature` 新增 `all_groups`
  字段（缺席 = 保持原值）；`GET` 回传 `all_groups`。

- **面板**：生效范围区新增「全部分组」开关，未选任何分组时显示琥珀色
  「未生效」徽标与提示行；全开时列表明暗禁用并提示忽略名单。

## 兼容

- 老版本落库的配置没有 `all_groups` 字段，解析后为零值 `false`。若旧配置的
  `group_ids` 为空（旧语义 = 全站生效），新语义下会变成「不换签」——这是刻意的
  收紧方向。前端加载时对老后端做回填：后端未回 `all_groups` 且名单为空时按
  全开处理，避免一次保存把线上生效范围悄悄收窄。
- 线上现值为 `group_ids=[29,1001,1009,1013]`，新语义下「只这 4 个分组」保持不变，
  需要一并写入 `all_groups=false`（等价于默认零值，可不写）。

## 测试

`backend/internal/service/thinking_signature_group_scope_test.go`：

| 用例 | 覆盖 |
| --- | --- |
| `TestThinkingSignatureGroupAllowed/全开时放行任意分组` | AllGroups 短路 |
| `TestThinkingSignatureGroupAllowed/全开时忽略名单内容` | 全开 + 残留名单 |
| `TestThinkingSignatureGroupAllowed/名单为空且未显式全开` | 本次收紧的核心 |
| `TestThinkingSignatureGroupAllowed/名单为空切片且未显式全开` | 空切片 ≠ 全开 |
| `TestThinkingSignatureGroupAllowed/名单为空且请求无分组` | 无分组 + 空名单 |
| `TestThinkingSignatureRewriteActiveHonorsGroupWhitelist` | 端到端四态 |
| `TestNewThinkingSignatureRewriteStateHonorsGroupWhitelist` | 三条出方向路径的公共构造入口 |

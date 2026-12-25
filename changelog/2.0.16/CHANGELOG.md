# IKUN2api 2.0.16

本次为 CRAG 原生内核（逐轮 Claude Code 进程）的三项稳定性与兼容性补强：冷启动历史导入、服务端工具误桥拒绝、时区/locale 生效，以及跨账号续接时旧上下文隔离。

## CRAG 冷启动历史导入（G1）

- 新增 `SlotTurn.History`：`ParseSlotTurn` 现在保留调用方 `messages` 中除触发消息之外的全部历史（文本、`tool_use`、`tool_result`），不再让内核查到不到前文就给出脱离上下文的回答。
- 新增 `cragkernel/history_seed.go`：冷启动（无快照、无 handoff）时用调用方历史合成 CLI transcript 种子（user/assistant/tool_result 行 + `prompt_snapshot` 附件，uuid/parentUuid 链、sessionId、cwd、version 齐备），再以 `--resume` 启动真实 Claude Code；触发消息仍走 CLI user frame 单独发送。
- 快照一致性：已有会话快照时，比对快照中的可见文本序列与调用方历史前缀；一致则沿用既有 `--resume` 续接，不一致（调用方编辑/压缩/删除历史、或首条 user 文本变化）时丢弃旧快照，用调用方历史重建新的原生会话。
- 历史中含非文本块（图片、文档等，`tool_result` 里的非文本按既有规则降级为占位文本除外）时标记 `HistoryNonText` 并回退既有 HTTP 路径，不改变 M1 行为。
- 新增单测：`TestBuildCallerHistorySeedRows_ChainBlocksAndSnapshot`、`TestSnapshotMatchesHistory`、`TestStripForeignThinkingSeed`、`TestParseSlotTurn_History`、`TestForwardViaCrag_ColdStartImportsCallerHistory`、`TestForwardViaCrag_EditedHistoryRebuildsTranscript`。

## 服务端工具误桥拒绝（G2）

- `web_search_20250305`、`code_execution_20250522`、`bash_20250124` 等由上游托管的服务端工具，以及缺少 `input_schema` 的工具，不再被补一个空对象 schema 当作客户端 MCP 工具桥出（此前模型会调用一个不存在实现的函数）。
- CRAG 路径遇到这类工具时直接返回 `400 invalid_request_error`（`crag kernel: tools not bridgeable through native transport: <names>`），不再回退 HTTP 路径；仅调用方自定义工具（`type=custom` 或省略 `type`，且带 `input_schema`）继续桥接。M1 槽路径与 HTTP 路径行为不变。
- 新增单测：`TestParseSlotTurn_NonBridgeableTools`、`TestForwardViaCrag_RejectsNonBridgeableTools`、`TestForwardViaCrag_CustomToolsStillBridge`。

## 时区与 locale 生效（G3）

- 槽内核设置 `crag.timezone`（IANA 时区名，写入前校验）与 `crag.locale` 新增；此前 `<env>` 段始终只输出 UTC，`TZ` 也固定为 UTC。
- 配置后 `<env>` 段输出对应的 `Timezone:` 与 `Locale:`，CRAG 原生进程环境导出 `TZ`，CLI 自身时间戳也随之时区化；两者留空保持原有 UTC 行为。
- 新增单测：`TestSlotKernelSettings_CragTimezoneLocale`、`TestForwardViaCrag_TimezoneLocaleInPromptAndEnv`。

## 跨账号续接隔离（G8）

- 会话快照新增 `account_id`，handoff 账本新增 `OriginAccountID`；同一 API key（租户）在调度到**另一账号**续接纯文本会话时，不再以旧账号产出的原生会话 `--resume` 重放（避免旧账号签发的 thinking/上下文落到新账号触发风控），改为用调用方历史在新账号上重建会话。
- handoff 工具续接跨账号时剥离旧账号的 thinking/redacted_thinking 块后再继续；既有租户粘性（跨账号续接按调用方 key 而不是上游账号）保持不变。
- 新增单测：`TestStripForeignThinkingSeed`、`TestSnapshotAccountIDPersists`、`TestForwardViaCrag_SnapshotFollowsOriginAccount`。

## 文档与验证

- `docs/SLOT_KERNEL.md` 新增 §11.19 记录以上改动。
- 单元测试：`internal/slotkernel`、`internal/cragkernel` 全量通过；`internal/service` CRAG/转发/校验相关用例通过；`go vet` 无告警。
- 实验机（真实 Claude Code 2.1.353 + mock 上游）端到端：冷启动多轮历史上游可见前文、改写历史重建会话、时区/locale 落在上游 system 与 CLI TZ、跨账号续接新建原生会话、服务端工具 400、隐藏注入与既有 E2E 全部通过（详见 §7）。

## 升级说明

- 升级前备份 PostgreSQL、配置与持久化目录（`DATA_DIR/slotkernel/crag/sessions.json`、`ledger.json` 兼容旧格式，新增字段缺省为零值）。
- 旧快照无 `account_id` 时按原行为续接；下次成功轮次写入所属账号后生效跨账号隔离。
- 无新增必填配置；`crag.timezone`/`crag.locale` 可选。

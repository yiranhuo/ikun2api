# IKUN2api

[![最新正式版](https://img.shields.io/github/v/release/yiranhuo/ikun2api?label=Release)](https://github.com/yiranhuo/ikun2api/releases/latest)

**基于 [Sub2API](https://github.com/Wei-Shaw/sub2api) 的 AI 网关与运营管理平台。**

支持 Claude、OpenAI / Codex、Gemini、Grok 等平台。在多账号、API Key、分组、计费与支付能力上，扩展用户工作台、账号维护、下游结算与链路诊断。后端使用 Go，前端使用 Vue 3，沿用 PostgreSQL 与 Redis。

[发布与下载](https://github.com/yiranhuo/ikun2api/releases/latest) · [新安装](deploy/README.md) · [带数据切换](deploy/MIGRATION.md) · [版本记录](changelog/) · [维护者发布流程](scripts/release/README.md)

## 相对 Sub2API 的主要扩展

持续合并上游修复，同时保留 IKUN2api 的协议处理、计费规则和原生页面。当前已合入 Sub2API **v0.2.24**；以下介绍本分支重点维护的新增功能与差异行为。

### 用户工作台与客户端接入

| 功能 | IKUN2api 的扩展 |
| --- | --- |
| **API Key 智能路由** | 一个 Key 可关联多个分组，配置有序备用分组，按模型与可用性路由；模型目录合并返回，客户端无需为每个分组分别配置 Key。 |
| **一键使用** | 在 Key 页面选择导入到 **CC-Switch** 或 **Magpie**，自动读取该 Key 可用的模型；保留手动导入。分组选择列表显示最近调价的涨跌与新分组标识。 |
| **模型广场** | 查看模型、可用分组、参考价与实付展示价，覆盖输入、输出、缓存读取、5m / 1h 缓存创建，以及按次、按张、按秒计价；支持人民币与美元展示。Claude / GPT 有已知原价时按原价展示，其他模型及无原价模型采用渠道价；展示规则与实际扣费配置分别管理。 |
| **实时号池与分享** | 展示开放分组内的 OAuth 号池、5h / 7d 用量百分比和并发，邮箱脱敏、隐藏具体金额。管理员配置可见分组，使用记录只展示访问者本人；支持带使用记录的只读分享链接、撤销及跨站自定义页面嵌入。 |
| **生图工作室与无限画布** | 内置独立生图工作室，支持图片生成、编辑及画布操作；补齐 base64 图片保存和结果读取，避免上游已生成、画布却取不到图片。 |
| **原生工单与运营页面** | 工单支持图片、未读筛选和管理员主动通知；内置教程、新闻、签到、盲盒、抽奖及窗口重置监控。抽奖可配置参与条件，并在保留已报名记录的情况下调整活动。 |

### 账号管理与请求调度

| 功能 | IKUN2api 的扩展 |
| --- | --- |
| **Claude 调度优化** | Anthropic 分组可开启「7d 时间临近优先调度」，窗口越临近刷新，调度权重越高；Claude OAuth 新会话结合额度水位选号，热会话结合缓存与排队压力决定等待或换号，保留限流、并发与会话绑定约束。 |
| **模型白名单与独立冷却** | 在选号和上游转发前校验账号模型资格，GPT WebSocket 每轮重新检查；上游明确返回模型不存在或过载时，可只冷却该账号的相应模型，其他模型继续使用，到期恢复。 |
| **OpenAI WebSocket** | 新建 OAuth 账号默认采用 WS 连接池与预热，保留显式关闭和强制 HTTP 设置；维持账号隔离、会话续接及 HTTP / SSE 客户端兼容。API Key 账号保留独立配置。 |
| **Fast / Ultra Fast** | OpenAI OAuth 与 API Key 账号可配置档位支持及倍率，并按模型覆盖；分组与用户自己的 Key 可强制选择档位，分组策略优先。使用记录显示实际档位和计费倍率，历史账单保留当时的规则。 |
| **代理故障保护与时区** | 绑定代理异常时暂停相关账号，恢复探测通过后再调度，并支持管理员手动恢复；代理故障不回退直连。请求时区可跟随代理出口，支持系统默认值和账号手动覆盖。 |
| **账号资料库与失效重登** | 集中管理、批量导入登录资料，并与 OAuth 账号关联；提供二次验证保护。失效重登支持查看、补充、编辑资料及单条操作，默认设置复用账号编辑的模型和分组组件，自动剔除已删除分组。 |
| **订阅标识与定时启停** | Claude OAuth 可手动选择订阅档位标识或恢复自动识别；账号支持定时及周期性启停，继续遵守账号健康、冷却和并发限制。 |
| **Claude 协议兼容** | 完善 Messages / Responses 转换中的思考签名保留；API Key 账号遇到明确的历史 thinking 签名错误时，可在同账号上清理相关历史并仅重试一次。 |

### 计费与站点运营

| 功能 | IKUN2api 的扩展 |
| --- | --- |
| **通用订阅** | 提供通用订阅管理、额度预留与结算账本，支持套餐配置和管理员调整，并保留重复请求的结算保护。 |
| **下游管理** | 标记下游用户，集中查看用量、充值和调价；复用每个用户已有的分组专属倍率，直接对照公开倍率修改，支持批量操作、列表排序及限制下游只能充值、不能购买订阅。 |
| **渠道定价联动** | 渠道模型价格可选择是否对下游生效，联动扣费、额度预留与展示；Fast / Ultra Fast 可配置独立倍率，账号和模型的显式设置优先。 |
| **记账收款** | 充值时可勾选「记账跑付」，先给额度、后登记收款；支持手动补记、部分收款、结清、备注、经办人与往来流水，收款和补记均不重复增加余额。 |
| **支付管理** | 扩展支付概览的统计维度；支付宝、微信可分别配置手续费，订单保留创建时的费率。 |
| **上游余额与告警** | 集中查看余额；同一上游多个 Key 的同口径读数不一致时显示最低有效值，支持排序、显示偏好，以及批量设置余额阈值、检查间隔和通知邮箱。 |

### 诊断、审计与隐私处理

| 功能 | IKUN2api 的扩展 |
| --- | --- |
| **原生连接诊断** | 在后台按请求查看鉴权、路由、连接、上游首响应、首个有效输出等阶段，区分客户端取消、连接失败和流式中断。使用 Go 有界队列异步批量写入，按时间分区及游标查询；正常请求保存摘要，异常、慢请求和少量成功样本保留详情。 |
| **内容审计** | 支持内容规则、审核记录与风控联动；优化 TypeSafe / Jev 对正常账号配置、运维与安全防护文本的误判，并按策略隔离、过期清理缓存，避免旧规则结果持续生效。 |
| **请求审计与使用记录** | 请求正文采用冷存储与历史增量保存，长会话按窗口读取；使用记录可自选筛选框与列，提供模型、推理强度、端点、分组、Token、首字与总耗时。异常高于 3000 tok/s 的记录改用总耗时重算，管理员可从邮箱菜单快捷筛选、查看充值或发送工单通知。 |
| **Claude 请求隐私过滤** | 清理已识别的客户端附加账单、网关与目录信息，保留正常对话需要的 system、工具和安全指导；原始客户端遥测在网关终止，脱敏摘要发送由系统设置控制，过滤不依赖发送开关。 |
| **IKUN Bridge 客户端与准入** | 提供 Windows／macOS Tauri 客户端，自动配置 Claude Code／Desktop、本地代理与隐私过滤，支持撤销和托盘运行；[源码、使用与打包说明](apps/ikun-bridge/README.md)。Anthropic 分组可开启「仅允许 IKUN Bridge」，沿用现有 Key 自动领证，在账号调度前校验。 |

## 从 Sub2API 带数据切换

在原服务器执行；Compose 部署先进入原部署目录：

```bash
curl -fsSL https://raw.githubusercontent.com/yiranhuo/ikun2api/main/deploy/migrate.sh | sudo bash
```

支持 **Linux systemd 与 Docker Compose 单实例部署**。先检查发布签名及数据库迁移兼容性，再停原应用、备份并切换；启动后核对业务数据，失败时按本次快照恢复。

迁入复用原 PostgreSQL、Redis、数据目录与数据卷，保留账号、用户余额、API Key、订阅、历史用量，以及 JWT、TOTP 和原有加密配置。

需要先做只读预检时：

```bash
curl -fsSL https://raw.githubusercontent.com/yiranhuo/ikun2api/main/deploy/migrate.sh | sudo bash -s -- --check
```

未知二开的数据库变更或迁移冲突会停止自动切换；自定义服务名、Compose 覆盖文件、备份位置及回退步骤见 [迁入与回退](deploy/MIGRATION.md)。

## 快捷添加 Claude 账号（管理后台内，无需脚本）

**账号管理 → 快捷添加**：把杂乱格式的会话密钥（`sk-ant-…`）和代理链接直接粘进文本框（或从 .txt/.json 文件读取），一次识别出多条：

```
sk-ant-sid01-aaaa… | socks5://user:pass@203.0.113.10:1080 | name: 主号
sk-ant-sid01-bbbb… | http://user:pass@198.51.100.7:8080
sk-ant-ort01-cccc…  setup-token  http://user:pass@198.51.100.8:3128
```

支持的写法：一行一个；`key | proxy | name` 混排；逗号/分号/空格分隔；`sessionKey=`、`proxy:`、`名称:` 等中文或英文标签；全角标点；`key` 之后另起一行的 `proxy:` 或独立的代理行会成为后续条目的默认代理；也接受 JSON 数组 `[{"session_key":"…","proxy":"…","name":"…"}]`。密钥按出现顺序与最近的代理配对，自动去重；`setup-token` / `oauth` 关键词可逐行指定类型。

点击「开始导入」后逐个串行执行：解析代理 → 按 `protocol+host+port+username` 复用已有代理（没有则 `POST /admin/proxies` 新建）→ 用**服务端 Chrome 指纹客户端**向 claude.ai 换 token（`POST /admin/accounts/cookie-auth` 或 `/setup-token-cookie-auth`）→ 建 Anthropic OAuth 账号（`POST /admin/accounts`，绑定代理、分组、并发/优先级，默认开 TLS 指纹）。界面只显示脱敏后的密钥尾号与每行进度/失败原因，密钥与换出的 token 不会回显。该入口等价于上面的导入脚本，全部在浏览器内完成。

> 注意：Claude 订阅账号没有可用的账密密码登录接口，必须使用已登录 claude.ai 的 session key；换 token 时需要能经所填代理访问 claude.ai。

## 一键导入 Claude 订阅账号（session key + 代理）

脚本 [scripts/import-claude-accounts.py](scripts/import-claude-accounts.py) 把「加代理 → 用 session key 换 OAuth token → 建 Anthropic 账号 → 校验」串成一步，只依赖 Python 3 标准库，等价于管理后台里手动走的那套流程（`POST /admin/proxies` → `POST /admin/accounts/cookie-auth` → `POST /admin/accounts`）。

```bash
# 单个账号
python3 scripts/import-claude-accounts.py \
  --gateway http://127.0.0.1:8080 --email admin@example.com --password '***' \
  --key 'sk-ant-sid01-...' --proxy 'socks5://user:pass@203.0.113.10:1080' \
  --name 'Claude-1' --group-id 2

# 批量：每行 SESSION_KEY|PROXY_URL|NAME|GROUP_IDS|TYPE（NAME 之后可省）
python3 scripts/import-claude-accounts.py \
  --gateway http://127.0.0.1:8080 --email admin@example.com --password '***' \
  --input accounts.txt --group-id 2 --tls-fingerprint
```

- 代理按 `protocol+host+port+username` 复用，已存在不会重复创建；新增后再绑定到账号的 `proxy_id`。
- 默认建 `platform=anthropic, type=oauth`（可刷新）；`--type setup-token` 走 inference-only 的 `/setup-token-cookie-auth`。
- 建议给账号绑定固定出口代理（CRAG 原生路径默认 `egress.require_bound_proxy=true`，没有绑定代理的账号会被调度跳过）。
- `--dry-run` 只打印计划；`--json-out` 输出结果摘要；session key 与换出的 token 不会打印到终端。

## 安装、更新与回退

新部署按 [安装说明](deploy/README.md) 选择 systemd、Docker Compose 或源码构建；已有 Sub2API 实例使用上面的带数据切换流程。

后续由管理员点击左上角版本号 → **检查更新** → **备份并一键更新**，无需自行合并源码。

- 只安装 IKUN 正式签名发布包，校验 **Ed25519 签名、SHA-256 与程序版本**，更新前执行兼容检查和完整备份。
- 保存独立的升级备份，支持回退；自动清理默认保留 **3 份**，可改为 1–30 份或关闭，恢复期间暂停清理。
- Compose 运行版本持久化到数据卷，旧镜像重启不会覆盖网页更新后的程序。首次从旧入口脚本升级时，仍需按版本说明更新一次应用镜像。
- 正式包由 **GitHub Actions** 构建，包含 Linux、macOS、Windows 二进制、完整源码及 Linux amd64 / arm64 容器和离线镜像。

## 文档与开发

| 内容 | 入口 |
| --- | --- |
| 部署、配置与源码构建 | [安装说明](deploy/README.md) · [部署说明](docs/DEPLOYMENT.md) |
| 原站切换、兼容检查与数据回退 | [迁入与回退](deploy/MIGRATION.md) |
| 各版本新增功能与修复 | [版本记录](changelog/) |
| 客户端请求头、TLS 获取与协议核对 | [客户端协议采样](docs/CLIENT_PROFILE.md) |
| Firefox、noVNC、代理与防直连配置 | [远程浏览器](docs/REMOTE_BROWSER.md) |
| 上游合并与本地功能保留规则 | [同步规范](同步规范.md) |
| 原生 Claude Code 透传、槽内核与 CRAG 内核（M0–M4 + §11） | [SLOT_KERNEL](docs/SLOT_KERNEL.md) · [claudewire 校验器](backend/internal/claudewire/README.md) |
| 云端构建、签名与发布检查 | [维护者发布流程](scripts/release/README.md) |

客户端采样工具、远程浏览器与网关转发分别记录各自的协议和身份信息。隐私过滤及协议兼容处理不代表上游账号风险保证。

## CRAG 逐轮原生内核（M0 之后，§11）

`backend/internal/cragkernel` 是闭源 CRAG 的 Go 等价实现，默认关闭（`slot_kernel_settings.crag.enabled=false` 时仍是 M1 常驻槽）。开启后每轮请求启动一个独立的原生 Claude Code 进程，而不是复用常驻进程。

| 能力 | 行为 |
| --- | --- |
| **逐轮独立进程** | 每轮 `turn-<uuid>` 目录 + 独立 PID；handoff 在停进程前从 transcript 读回种子；结束后无残留进程 |
| **prompt_spec v1** | `official / official_full / zero / custom` 四档预设；`custom_blocks` 与 `caller_system_policy=preserve｜replace` 经管理端 `PUT /api/v1/admin/slot-kernel/settings` 的 `crag` 字段配置 |
| **native_handoff 状态机** | `idle → running → awaiting_caller_tool_result → completed`，`tool_use` 经 SDK MCP 桥原样交还调用方，不重跑客户端工具；一次回复里的多个 `tool_use` 作为**整批**交接（真 CLI 顺序发 `tools/call`，内核不等齐所有 call），账本按整批 id 绑定，缺项 502 / 重放 409 |
| **续接账本** | `tool_result` 绑定 `tool_use_id + 工具名 + 规范化参数哈希`；重放 **409 `tool_result_replayed`**，过期 **410 `tool_result_expired`**，篡改历史/跨租户/跨会话 **502 `native_handoff_conflict`**，缺项 `native_handoff_incomplete`，未知 id `native_handoff_missing`；失败不消耗 handoff |
| **持久化** | `data/slotkernel/crag/ledger.json` 与 `sessions.json` 原子落盘（0600）；重启后墓碑仍拒重放、未过期 handoff 与 transcript 快照继续可用，24h 后由 `Prune` 清理 |
| **native_tools_mode** | `crag.native_tools_mode` ∈ `caller｜preserve_native｜merge_native`（默认 `caller`，对齐 vm2api CRAG）：`caller` 禁用内建工具、调用方工具全部桥接；`preserve_native` 内层 CLI 用自己的内建工具执行工具并只返回文本；`merge_native` 内建工具 + 调用方桥接工具并存，只有桥接工具进 handoff，builtin `tool_use` 流式/非流式都从响应里过滤掉 |
| **参数兼容** | 白名单：`model/messages/system/tools/thinking/stream/max_tokens/context_management/output_config(effort)/diagnostics/metadata`；`temperature`/`top_p`/`top_k`/`stop_sequences`/`tool_choice`/`service_tier` 经 `CLAUDE_CODE_EXTRA_BODY` **透传给原生 CLI**（值不合法才回退 HTTP）；其它非空参数（`mcp_servers`、`container` 等）与非文本内容块（图像）**显式回退 HTTP**，不静默丢参（M1 槽路径兑现不了采样参数，同样回退） |
| **会话键与租户** | 优先 `metadata.user_id.session_id`；缺失时用 `gh:` + 租户/会话上下文/首条用户文本的稳定派生键，纯文本轮与 `tool_result` 轮落到同一快照。账本与快照按**调用方 API Key**（`key:<APIKeyID>`，无 key 身份时 `acct:<账号ID>`）隔离：同一把 key 的续接轮换到同组另一台上游账号照样续接，换 key / 换会话仍 502 `native_handoff_conflict` |
| **响应侧计费/限流漂移监控（防封遥测）** | 读上游 `usage.service_tier`（≠`standard`）与 `anthropic-ratelimit-unified-status`（∉ `allowed｜allowed_warning`）：crag/硬闸响应由 `TelemetryGate.OnAPIResponse` 观测（MITM 读全量响应体；明文分支 `TeeReader` 镜像上限 1 MiB），HTTP 四个响应处理器（普通/透传 × 流式/非流式）同样上报；admin `GET /api/v1/admin/slot-kernel/billing` 与 `/overview.billing` 给出快照（观测/非标准/告警计数、最近观测、最近告警理由、按账号分布），指标 `slotkernel_billing_{observed,nonstandard,alarm}_total`，告警规则 `SlotKernelBillingNonStandard`（`increase(...[5m]) > 0`）；纯观测不阻断，冷却 60s | `SLOT_KERNEL.md` §11.15 |
| **crag 出站 wire 观测（防封遥测）** | crag 逐轮进程经本地遥测硬闸的 `/v1/messages` 出站请求由闸门带账号标记采样进 wire 漂移环（`/api/v1/admin/slot-kernel/wire`、`drift_score`），账号通过代理 URL 标记归属，标记转发前剥离、不进头名/头值；`egress_block=false` 时不生效 | `SLOT_KERNEL.md` §11.14 |
| **设备身份固定（防封）** | 每个上游账号在 `data/slotkernel/crag/acct-<N>/identity.json` 持久一份 CC `userID`/`machineID`，每轮由内核写入该轮 `claude-config/.claude.json`，上游 `metadata.user_id.device_id` 不再逐轮轮换（修复前同会话连续两轮 device_id 不同）；调用方 `metadata.user_id.device_id` 不会被转发；重启后身份不变 |
| **中性工作目录与自述（防封）** | crag CLI 以稳定中性 cwd 运行（默认 `/home/user/work`，`crag.working_dir` 可配），出站 `<env>Working directory`、`Primary working directory`、转写 `cwd` 不再出现网关内部 `slotkernel/crag/acct-N/turn-uuid` 路径；`official_full` 的 guidance 不再自述「behind a gateway」；旧快照里遗留的内部路径与旧自述在续轮前擦除 |
| **鉴权与容量** | 仅 OAuth + anthropic 账号；`max_slots` 并发轮次上限、`max_slots_per_account` 单账号上限，超限 503 `slot_busy`（或按 `http_fallback` 回退） |

### 验证结果（2026-12-24，真 claude 2.1.353 Linux，43 隔离库）

| 场景 | 结果 |
| --- | --- |
| turn1 非流式（tools + system + think budget） | 200，0.3 s，`tool_use` 原样返回，PID 每轮不同，结束后无残留 claude 进程 |
| turn2 流式 `tool_result "42"` | 200，SSE 文本 `tool-result-seen:<id>`；上游收到 `tool_result` 原文 `is_error=false`，无 interrupted 占位，未重发 `tools/call` |
| turn3 原样重放 turn2 | **409** `tool_result_replayed`，未启动新进程 |
| 篡改历史 `tool_use.input` | **502** `native_handoff_conflict`，不消耗 handoff；改回后重试 200 |
| TTL=2 s 过期后提交 | **410** `tool_result_expired` |
| 网关重启后 | 已消费 id 仍 409；未消费 handoff 续接 200；快照恢复后文本续轮正常 |
| 多模态 `tool_result`（image/png） | 显式回退 HTTP，上游收到完整原始 base64 字节（流式 200） |
| 多工具批次：每批 2 个 `tool_use` × 连续 2 批（`crag_multi_e2e.py`，真 CLI） | turn1 200 返回整批 2 个 `tool_use`；只回 1 个结果 **502** `native_handoff_incomplete`；整批（含 `is_error=true`）续接 200 返回新一批；重放 / 已提交批次的残缺集 **409** `tool_result_replayed`；两批结果回传后 200 SSE 回显 4 个结果；结束后无残留 claude 进程 |
| `persona_preset=custom` + `replace` / `preserve` | 上游 `system` 只含 custom 块（replace）或在末尾追加调用方块（preserve）；空 custom / 非法 policy 400 |
| M1 槽路径两轮工具调用（`crag.enabled=false`） | 同一 PID 续轮，SSE 200，上游收到 `tool_result "42"`，SDK MCP 桥可用 |
| 本地单测 | `cragkernel` + `slotkernel` 全绿；网关 `-tags unit` 的 crag/slot 用例全绿；`go vet ./internal/cragkernel ./internal/slotkernel` 干净 |
| 容量满 + `http_fallback.enabled`（`max_slots=1`，6 并发） | 6/6 200：1 个 crag 原生 `tool_use` + 5 个 HTTP 回退 SSE；关闭回退时 1 原生 + 5 个 503 `slot_busy`；结束后无残留 claude 进程 |
| **真 Claude Code 客户端直连网关**（`real_client_e2e.py`，客户端零改动，工具 = 客户端自己的 12 个内建工具） | 外→内→外闭环：客户端拿到 `tool_use Bash {"command":"echo crag-outer-ok"}` → 本地执行 **Bash** → 回传 `tool_result "crag-outer-ok"`（`is_error=false`）→ crag 续轮 → 客户端 `result/success` `outer-result:crag-outer-ok`；上游首个请求即含全部 11 个可见工具（无 `ToolSearch` 门槛），无残留 claude 进程 |
| 真客户端多轮多工具批（`real_client_rounds.py`，3 轮 × 批 2 + 批 1） | 内层模型分两批交出 `toolu_rnd0001_1/2`、`toolu_rnd0002_1`；外部真 CC 客户端两次本地 Bash 执行并回传结果；第二轮后再由模型输出 `outer-final:crag-round-2 \|\| crag-round-1 \|\| crag-round-3`，`result/success`，`is_error=false`，无残留 claude 进程 |
| 同一把 API Key 的续接跨上游账号（`cross_account_e2e.py`，账号 1 停用 → 账号 2 承接） | 开轮 200 返回 `toolu_mock0040`；换另一把 key 提交同一 `tool_result` → **502** `native_handoff_conflict`（`belongs to another tenant`）且不起进程；原 key 续接落到同组账号 2 → **200** SSE 文本；账本 `Tenant=key:1`（旧 `acct:1` 记录加载时自动迁移）；同 key 重放 → **409** `tool_result_replayed`；结束后无残留 claude 进程 |
| `native_tools_mode`（`crag_native_e2e.py`，真 CLI 43 实测） | 非法值 400；`preserve_native`：200 纯文本、内层 Bash 在 CLI 进程内执行并回填、调用方看不到任何 `tool_use`；`merge_native`：每轮只交出桥接 `t1`（无 `Bash` 泄漏），多批续接 200、重放 409；`caller` 回归：`--tools ""`、turn1 `tool_use` → turn2 200、零工具请求上游 `tools==[]`；全部场景结束后无残留 claude 进程 |
| 采样/工具控制参数透传（`crag_extra_e2e.py`，OAuth 账号，真 CLI 43 实测） | 请求带 `temperature:0.35, top_p:0.9, top_k:40, stop_sequences:["STOPX"], tool_choice:{"type":"auto"}, service_tier:"auto"` → **200 `tool_use`**（由 CRAG 原生内核服务，未回退 HTTP），上游 raw 同时出现全部 6 个字段，`model`/`max_tokens`/`thinking`/`output_config` 仍由内核控制；`tool_result` 续接 200；重放 409；结束后无残留 claude 进程 |
| 每账号设备身份稳定（`crag_identity_e2e.py`，真 CLI 43 实测） | turn1 `tool_use` + turn2 `tool_result` 续接两轮上游 `metadata.user_id.device_id` 相同，等于 `acct-2/identity.json` 的 `userID`；`session_id` 一致；turn2 200；无残留 claude 进程 |
| 响应侧计费/限流漂移监控（`crag_billing_e2e.py`，真 CLI 43 实测） | `:18921` 返回 `service_tier=priority` + `unified-status: rejected`：crag 两轮后 `observed 0→2`、`non_standard 0→2`、`alarm 0→1`，`last_observation` 为 `priority/rejected/five_hour`，`last_alarm.reasons` 含 `service_tier=priority`、`unified-status=rejected`；`:18922` `standard/allowed` 对照 `observed→3`、`non_standard` 不变；`/metrics` 含三个 `slotkernel_billing_*_total`、`?format=alerts` 含 `SlotKernelBillingNonStandard`、`/overview.billing` 存在；带 `temperature` 的 HTTP 回退路径探针 `observed 3→4`（钩子被调用） |
| crag 出站 wire 观测（`crag_wire_e2e.py`，真 CLI 43 实测） | `wire.sample_rate=1.0` 下 crag 请求前 `/wire` 0 条 → 后 2 条（`account_id` 1/2），`has_billing=cch_present=cch_match=fp3_match=fp_version_match=true`，`reasons` 空，头名不含 `proxy-authorization`；无残留 claude 进程 |
| 中性 cwd + 自述去网关化（`crag_antiban_e2e.py`，真 CLI 43 实测） | 两轮续接 200；新抓包 raw 108/109 中 `/root`、`m0-verify`、`slotkernel`、`turn-`、`behind a gateway` 出现次数均为 0；出站只有 `Working directory: /home/user/work` 与 `Primary working directory: /home/user/work`；无残留 claude 进程 |
| **隐藏注入（usage 扣减 + 响应/SSE 擦除，2.0.13 起默认开启）**（`crag_hidden_e2e.py`，真 CLI 43 实测） | 2.0.13 起 `crag.enabled=true` 即生效、无需配置（`{"official_full": false}` 才关闭）。实测以显式 `crag.usage_passthrough_presets={"official_full":true}` 复现：第三方调用方看不到注入的 persona：非流式 `content` 为 `"HELLO  WORLD"`（注入句被整段擦除），流式 delta 只剩 `["HELLO ", " WORLD"]`；`message_start.usage` 由 30/100/300（input/cache_creation/cache_read）扣减为 30/100/221；`usage_logs` 落库即扣减后的值（id 201-203，total_cost 0.0010605）；关闭开关时原文与 430 原始用量原样返回（id 204）。2.0.13 默认开启 43 实测（配置不带 `usage_passthrough_presets`）：非流式/流式均 `"HELLO  WORLD"`、usage 30/100/221、`usage_logs` id 221-222；显式 `{"official_full": false}` 原文 + 430（id 223-224）；官方形态请求豁免（430 不扣、不擦），`FAILURES []` |
| **原生路径账号限流/会话窗回写** | crag 与 M1 槽的本地遥测硬闸带账号标记（`crag-a<ID>`），响应侧 `TelemetryGate.OnAPIResponse` 把 status+header+body 交给 `RateLimitService`：≥400 → `HandleUpstreamError`（429/529 冷却、401 禁用），<400 → `UpdateSessionWindow`（5h 会话窗、7d 被动用量）；M1 槽代理 URL 也带标记（`TaggedProxyURL`），不再漏记。43 实测（`writeback_e2e.py`，`mcp_mock_rl.py` 三种模式）：200 + unified-5h 头 → 账号 1 `session_window_status=allowed`、`session_window_end≈now+7200`、`session_window_start=end-18000`、`extra.session_window_utilization=0.42`、`passive_usage_7d_utilization=0.10`；429 + 5h-status `rejected` + reset now+3h → `rate_limit_reset_at≈now+10800`、`rate_limited_at` 置位；529 → `overload_until≈now+600`；`POST /api/v1/admin/accounts/:id/clear-rate-limit` 后字段清空 |
| **模拟模板灰度 / 计费告警自动回滚** | `GET/POST /api/v1/admin/slot-kernel/canary`：`{candidate, percent, reset}`；按 `accountID%100 < percent` 稳定分流到候选模板；任一计费告警（`usage.service_tier≠standard` 或 unified-status 非 allowed）把 canary 置为 `tripped` 并持久化到 `slot_kernel_canary`，所有账号回落到稳定模板，直到人工 `reset` 或重新下发 candidate。43 实测（`canary_e2e.py`，`percent=2`）：账号 1（桶 1<2）上游收到 `CANARY_E2E_CANDIDATE_SENTINEL` 候选模板、账号 2（桶 2≥2）收到默认稳定模板；billing mock `:18921`（priority+rejected）一轮即 `tripped=true`、`tripped_reason=billing_alarm: service_tier=priority,unified-status=rejected`，trip 后账号 1 回落稳定模板；重启网关后 tripped/reason/候选/比例仍在；`{reset:true}` 后账号 1 重新命中候选模板，`percent=0` → `active=false` |
| M1 槽路径回归（`slot_real_e2e.py`，crag 关闭） | `ENABLE_TOOL_SEARCH=false` 注入后仍 PASS：同 PID 续轮，SSE 200，上游收到 `tool_result "42"` |

完整契约、错误码表与已知边界（VM/KVM 隔离未实现、`relocate_user` 未提供、快照上限 256 会话）见 [SLOT_KERNEL](docs/SLOT_KERNEL.md) §11。

## 许可与致谢

感谢 [Sub2API](https://github.com/Wei-Shaw/sub2api) 及相关开源项目的贡献。采用 [GNU LGPL v3.0 或更高版本](LICENSE)，并附带其引用的 [GNU GPL v3](COPYING.GPL)。版权与修改声明见 [NOTICE](NOTICE.md)；独立生图工作室保留其 [MIT 许可证](frontend/studio/LICENSE)。

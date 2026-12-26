# IKUN2API 3.0.7

## 镜像内置 Claude Code CLI，首次启动自动启用 CRAG（开箱即用）

本版在 claude-only 分支（v3.0.6）之上，把 CRAG 槽内核所需的 Claude Code CLI 直接打进运行镜像，并在首次启动时自动写入一份可用的默认配置，部署方只需 `docker compose up -d`，不再需要手工挂载 `/opt/crag-lab`、不再需要 glibc loader 包装脚本，也不用进管理面逐项配置。

### 镜像内置 Claude Code CLI（不需要 glibc，不需要宿主挂载）

- `Dockerfile`、`Dockerfile.localbuild`、`Dockerfile.goreleaser` 的最终镜像阶段下载 npm 官方 musl 版 CLI 并解压到 `/opt/claude-code/claude`（同时带 `LICENSE.md`、`README.md`，权限 755）：
  - `linux/amd64`：`@anthropic-ai/claude-code-linux-x64-musl@2.1.353`，sha512 `c0b15ccd84f3bb4959b64a33feab994e4cd1c6f6984c1ad2e516be11bdf4010754888d7f2b225b325f836e82f3fa474f316dc58b8f7b5f4efb695519ef15b149`
  - `linux/arm64`：`@anthropic-ai/claude-code-linux-arm64-musl@2.1.353`，sha512 `807eff6f7de42ab4021a2840c6790f0f668eb3dd8814d8df7acd85c652e76837a497fb540e9030daeb556cd59ef2fe3d3e9e5f1388c5ec6c0f995575d3773536`
- 下载后强制校验 sha512，再 `tar` 解压并 `chmod 755`；Alpine（musl）原生直接执行，不再需要 `/lib64/ld-linux-x86-64.so.2` 之类的 glibc loader。
- 新增构建参数 `CLAUDE_CODE_VERSION`（默认 `2.1.353`）与 `CLAUDE_CODE_BASE_URL`（默认 `https://registry.npmjs.org`，可用镜像源覆盖）；`TARGETARCH` 自动区分 amd64/arm64，未由 buildx 传入时回退 `uname -m`。
- `.github/workflows/release.yml` 在构建 `linux/amd64` 镜像后实际运行 `/opt/claude-code/claude --version` 并断言输出 `2.1.353 (Claude Code)`；`linux/arm64` 镜像在 CI 中校验文件存在且可执行。

### 首次启动自动写入默认槽内核 + CRAG 配置（已有配置绝不覆盖）

- 新增 `backend/internal/service/slot_kernel_bundled.go`，`ProvideSlotKernelService` 开头（迁移完成之后、服务启动之前）调用 `SeedBundledSlotKernelSettings`：
  - 仅当 `settings` 表里**没有** `slot_kernel_settings` 行时写入；管理员保存过的任何配置（即使 `enabled=false`）都不会被修改。
  - 仅当探测到可执行且 `--version` 等于 `2.1.353` 的 CLI（默认 `/opt/claude-code/claude`，可用 `IKUN_CLAUDE_CLI_PATH` 覆盖）时才写入；CLI 缺失时保持未配置，版本不一致/不可执行时记日志并保持默认禁用（fail-closed）。
  - 写入前经 `slotkernel.ValidateSlotKernelSettingsStruct` 严格校验，写库后 `provider.Invalidate()` 立即生效；日志 `[slotkernel] seeded bundled defaults: cli_path=… cli_version=2.1.353 crag=official_full`。
- 默认值：`enabled=true`、`version=2.1.353`、`default_mode=slot`、`modes.slot=[anthropic-oauth]`、`process.cli_path=/opt/claude-code/claude`、`process.required_version=2.1.353`、`process.max_procs=1`、`capacity.max_slots=2`、`capacity.max_slots_per_account=1`、`capacity.queue_timeout_seconds=120`、`telemetry.egress_block=true`（TelemetryGate 按账号绑定代理出站，v3.0.5 修复）、`egress.require_bound_proxy=true`、`crag.enabled=true`、`crag.persona_preset=official_full`、`crag.continuation_ttl_seconds=60`、`crag.native_tools_mode=caller`、`crag.working_dir=<DATA_DIR>/slotkernel/work`、`crag.timezone=$TZ`（合法 IANA 时）。
- 关闭自动写入：`IKUN_SLOT_KERNEL_AUTOSEED=false`（或 `0`/`off`/`no`）。
- 使用条件：Anthropic OAuth 账号必须绑定可用代理；无代理账号走 CRAG 返回 `503 slot_no_proxy`，不会直连。
- 已有实例升级不会被改写 `cli_path`；要切换到内置 CLI，请把 `slot_kernel_settings.process.cli_path` 改为 `/opt/claude-code/claude`。

### 文档

- `docs/SLOT_KERNEL.md` 新增 §12「镜像内置 Claude Code CLI 与首次启动自动配置」。
- `docs/DEPLOYMENT.md` 新增「镜像内置 Claude Code CLI（v3.0.7+）」；`deploy/DOCKER.md` 新增 Bundled Claude Code CLI 章节。

### 测试

- 后端：`go build ./...` 通过；`go test -tags unit ./internal/service/ -run 'TestSeedBundledSlotKernelSettings'` 通过（5 个子例：CLI 缺失不写、匹配 CLI 写入完整配置且二次调用不覆盖、版本不一致报错且不写、环境变量关闭、已有管理员配置绝不覆盖）。完整回归见发布 Actions 记录。
- 镜像：CI 构建后 `docker run --rm --entrypoint /opt/claude-code/claude <image> --version` 断言 `2.1.353 (Claude Code)`；冒烟脚本 `scripts/release/smoke_frontend.py` 照常执行。Dockerfile 里的下载/校验/解压/`--version` 代码块已在 `alpine:3.21` 容器内单独实跑通过（sha512sum OK，输出 `2.1.353 (Claude Code)`）。
- 本版不包含 OAuth 页面内置浏览器（暂缓），也不改 CRAG 调度与 HTTP 回退语义。

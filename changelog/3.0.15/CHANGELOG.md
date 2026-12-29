# IKUN2API 3.0.15

本版修一个拖了三天、只在「相对槽目录」部署上暴露的 CRAG 根 bug：**每轮原生 CLI 拿到的设备身份都不是 `acct-<id>/identity.json` 里那一个**，而是每轮新随机生成一个（43 与 149 都中招）。同时补上 v3.0.14 之后在 149 上做的升级与账号迁移验证结论。

## 改了什么

### CRAG：槽内核目录统一锚定绝对路径（设备身份稳定问题根治）

- 根因：`ProvideSlotKernelService` 在 `DATA_DIR` 未设时用相对路径 `data/slotkernel` 作槽根（镜像默认就是未设）。`cragkernel.NewKernel` 直接拿 `svc.SlotDir("crag")` 当 `baseDir`，于是：
  - 内核写身份种子 `turnDir/claude-config/.claude.json` 走的是**服务进程 cwd**（`/app`）→ 实际落在 `/app/data/slotkernel/crag/acct-N/turn-…`；
  - 子进程拿到的环境变量 `CLAUDE_CONFIG_DIR/HOME/TMPDIR` 是相对路径，而 CLI 的 `cmd.Dir` 是绝对的 `crag.working_dir`（`/app/data/slotkernel/work`），相对路径按 CLI 的 cwd 解析 → 变成 `/app/data/slotkernel/work/data/slotkernel/crag/acct-N/turn-…/claude-config`。
  - 两边不是同一个目录：CLI 找不到种子 `.claude.json`，每轮现场随机 `userID/machineID`；`loadOrCreateIdentity` 在 `/app/data/slotkernel/crag/acct-N/` 写/读的 `identity.json` 因此和上游看到的 `metadata.user_id.device_id` 完全无关。线上观测：43 `acct-1038` 连续 6 轮的 `.claude.json` userID 各不相同，且没有一轮等于 `identity.json` 的 `ec334398…`；`work/data/slotkernel/crag/acct-1038/` 下堆了 783 个 turn 目录（含 `claude-config`），顶层 `acct-1038/` 只有 `identity.json`。
- 修复：
  - `internal/service/slot_kernel_wiring.go`：`baseDir` 在 autoseed 之前 `filepath.Abs` 归一。
  - `internal/slotkernel/service.go`：`NewSlotKernelService` 内对 `baseDir` 做 `filepath.Abs`（兜住其它调用方与宿主 CLI）。
  - `internal/slotkernel/process.go`：`BuildSlotEnv` 与 `StartCcProcess` 对 `slotDir` 做 `filepath.Abs`，交给 CLI 的 `HOME/CLAUDE_CONFIG_DIR/TMPDIR` 永远是绝对路径。
  - `internal/cragkernel/kernel.go`：`NewKernel` 对 `base` 做 `filepath.Abs`，turn 目录、身份文件、续接账本同树。
- 不在本版做：已有部署上已经散落的 `identity.json` 不自动迁移/不回填；历史 turn 目录不自动清理（脚本见下）。

### 回归测试

- `internal/slotkernel/base_dir_test.go`：`TestSlotKernelService_RelativeBaseDirNormalisedToAbsolute`、`TestBuildSlotEnv_RelativeSlotDirBecomesAbsolute`。
- `internal/cragkernel/base_dir_test.go`：`TestNewKernel_RelativeBaseDirIsAnchoredAtServerCwd`（身份文件绝对、跨 kernel 重启不变）。
- `internal/service/gateway_crag_relative_base_test.go`：`TestForwardViaCrag_RelativeBaseDirStillThreadsDeviceIdentityIntoCLI` —— 端到端走一遍 `Forward → tryCragForward → 子进程`，假 CLI 记录自己实际读到的 `$CLAUDE_CONFIG_DIR/.claude.json` 的 `userID`：修复后两轮都等于持久化的 `identity.json`，且 `CLAUDE_CONFIG_DIR` 为绝对路径、CLI 不再在 `crag.working_dir` 下造出 `data/slotkernel/crag/...` 影子目录。已用「撤掉修复」验证该测试在旧代码上确实 FAIL：旧代码第一轮就报 `cragkernel: transcript does not contain tool_use rows for [toolu_crag0001]`。

### 同一根因的第二个症状：tool_use 交接 / 续接在相对槽目录上失败

- 因为内核读 transcript 的路径（`turnDir/claude-config/projects/<enc(cwd)>/<native-id>.jsonl`，按服务 cwd 解析）和 CLI 写的路径（按 `crag.working_dir` 解析）也不是同一个，默认配置（`DATA_DIR` 未设）下：带 caller 工具的一轮 handoff 会在 3 秒等待后以 `transcript does not contain tool_use rows` 失败；续接轮 `--resume` 也读不到内核写入的种子 transcript（线上 43 日志里出现过的 `No conversation found with session ID` 即此类）。绝对路径锚定后两边同树，这两个症状一并消除（见上面端到端用例与 `TestForwardViaCrag_PerTurnHandoffAndContinuation`）。

## 测了什么

- `CGO_ENABLED=0 go build ./...` 通过；`gofmt -l internal` 无输出。
- `go test ./internal/slotkernel/ ./internal/cragkernel/ -count=1` 全绿（含上述新用例与既有 `TestKernel_IdentityIsStablePerAccountAndSeededIntoClaudeJSON`）。
- `CGO_ENABLED=0 go test -tags unit ./internal/service/ -run 'TestForwardViaCrag|TestClaudeOAuth|TestForwardHTTPMimic|TestForwardViaSlot' -count=1` 全绿（含新端到端用例）。
- 线上验证（部署本版后）：149 与 43 各跑一轮 `/v1/messages`，检查实际 turn 目录下 `.claude.json` 的 `userID` 等于 `acct-<id>/identity.json`，且不再在 `crag.working_dir` 下产生 `data/slotkernel/crag/...` 影子目录。

## 已知边界

- 修复只保证「从现在起」每轮用同一个持久身份。升级前线上已经发出去的每轮随机 device_id 无法撤回；43 的 `identity.json` 是 2026-12-26 建号时生成并一直未被真正使用过的那一个（`ec334398…`），本版起才会被真正带上。
- `crag.working_dir` 指向的目录仍会被 CLI 当作 cwd，只是不再影响 `$CLAUDE_CONFIG_DIR` 的解析。
- 历史遗留目录（43 的 `work/data/slotkernel/crag/` 约 61MB、149 的约 6MB）需要手动清理，不随升级自动删。
- 既有基线失败未处理：后端 `TestCreateAndRedeem_Subscription*`，前端 `openaiFastPolicyLocales`、`channel-monitor-v2 designSystem`、`platformFilterCatalogUsage`、`AdminAccessKeysSettings.i18n`。

## 不做清单

- 不轮换 `identity.json`；不重建账号；不重新登录；不把 Chrome / noVNC / Mihomo / Xray 打进镜像；不改 `sync-upstream.yml`；不合并上游。

## 回滚方法

- 把 149/43 的 `.env` 中 `IKUN_VERSION` 改回 `3.0.14`，删除旧镜像后 `docker pull ghcr.io/yiranhuo/ikun2api:3.0.14 && docker compose up -d`。注意回滚会回到「每轮随机 identity」的状态，且此前已把 `identity.json` 拷到正确位置，回滚后仍不会被读取。

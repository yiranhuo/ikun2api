# claudewire

Claude Code 客户端请求体「线格式」校验器（只读、无副作用）。M0 / P0-07 交付。

校验对象是经网关转发的 `/v1/messages` 原始 JSON body，针对 Claude Code 2.1.353 实测的 billing 归因块：

| 项 | 规则 | 依据 |
|---|---|---|
| billing 块位置 | `system` 数组中 `text` 以 `x-anthropic-billing-header:` 开头的块 | 2.1.353 抓包（全部带 billing 的样本都在 system 块内） |
| 标签 | `cc_version=<semver>.<fp3>; cc_entrypoint=<ep>; cch=<5 hex>; ...` | 同上 |
| `cch` | `xxhash64(归一化 body, seed=0x4d659218e32a3268) & 0xFFFFF`，5 位小写 hex | 与 CLIProxyAPI / OmniRoute PR #19761 独立实现同构；420 份抓包 410/410 命中 |
| 归一化 | `cch=00000` 占位后，清空每个 `"model"` 字符串值、删除数值型 `max_tokens` 成员（含 tools schema 内）；另支持对象级归一化 | 逐字节对拍 CLI 真实行为 |
| `fp3` | `sha256("59cf53e54c78" + utf16le(message[0]))` 前 3 hex（取首条 user 文本的 [4,7,20] 码元 + semver） | 2.1.337 源码反推 + 176/176 抓包复算 |

## API

```go
import "github.com/MACOS-DO/sub4api/internal/claudewire"

r := claudewire.VerifyBody(rawBody)
// r.HasBilling / r.CCHPresent / r.CCHMatch / r.FP3Match / r.Got / r.Want / r.Reasons

bf, ok := claudewire.ParseBillingFromBody(rawBody)
// bf.Version / bf.Semver / bf.Entrypoint / bf.CCH / bf.Fields

want, ok := claudewire.RecomputeCCH(rawBody)   // 非字面 cch 时返回 ok=false（保守）
got, want, ok := claudewire.VerifyCCH(rawBody)
gotFP, wantFP, ok := claudewire.VerifyFP3(rawBody, bf)
```

## 测试

```bash
cd backend
CGO_ENABLED=0 go test -tags unit ./internal/claudewire/ -count=1
# 对全量抓包做对拍（可选，需提供 glob）：
CC_WIRE_CAPTURE_GLOB='/path/to/experiments/cc353-telemetry/raw.*/*' \
  CGO_ENABLED=0 go test -tags unit ./internal/claudewire/ -run TestAgainstAllCaptures -count=1
```

- 默认 15 个用例全 PASS（12 份 testdata `.raw`，10 份带 cch 全命中、2 份无 cch、12 份 fp3 匹配）。
- 全量对拍输出与独立 Python 实现逐字段一致：`{"files":420,"total":420,"cch_present":410,"cch_match":410,"mismatch":0,"no_billing":0,"unreadable":0}`；`fp3` 有 3 份历史样本不匹配（非 testdata，已知）。

## 不做什么

- 不生成/伪造 billing 头，不签名出站请求（那是 M0 网关 `native_claude_code_passthrough` 的职责：原样透传客户端已带的内容）。
- 不解析 `cc_exact_input` / `cc_expect_cached` / `cc_sidecar`（只有 SDK/控制平面选项对象存在时才会出现，普通 CLI 抓包不会产生）。

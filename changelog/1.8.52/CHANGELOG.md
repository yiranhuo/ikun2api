# 1.8.52

## 修复：签名替换（铸签源）的三处逻辑错误

1.8.49 引入了「账号级签名替换」：面板上勾选一个或多个 Anthropic API Key
账号作为铸签源，让它们现场铸出一枚上游真签名，替换掉网关发给客户端的签名。
这个功能默认关闭，但**一旦目标用户打开，其中两个错误会直接把正常请求打成 400**。
本版逐一修掉，并补上回归测试。

### BUG A：铸签真签被当成假签名写进映射表（会打死正常用户）

换签下发的签名分两种：本地私钥自签的、铸签源现场铸出来的。
两种都被写了「下发签名 → 上游真签名」的映射表项，但它们的语义完全不同：

- 本地私钥签**必须**记账，回放时要靠这张表换回上游真签；
- 铸签签本身就是上游真签，回放时走 `restoreThinkingSignatures` 的
  「不是我们的签 → 原样放行」分支即可，不需要也不应该记账。

问题出在成本上：铸签池只有 `thinkingSignatureMintPoolSize`（3）枚签名，
`thinkingSignatureMintRefreshAfter`（8 分钟）才换新，也就是**同一枚签名会被
不同用户、不同请求、不同 thinking 正文反复复用**。把它当 key 记账，
映射值就会被后到的请求不断覆盖。客户端 A 拿着自己那段正文回放时，
查到的却是客户端 B 的正文摘要，`BindThinkingContent` 判定不符，
当场按 `Invalid signature in thinking block` 返回 400。

修法：铸签签根本不进映射表（流式与非流式两条路径都加 `&& !minted`）。

### BUG B：铸签源指回本网关时，下发了我们自己的假签名

铸签源账号的 `base_url` 如果指向本网关（灰度环境、集群内互指、配置写错），
铸签拿回来的就不是上游真签，而是我们自己的私钥签。
这枚签下发后回放时，"确实是我们的签" + "映射表里没有" = `reject_unknown`
直接 400。

修法：新增 `acceptMinted()`，用 `!IsOursLenient()` 否掉自家签，
拒绝后老实回落到本地新签一枚——契约仍然是「绝不出现没有签名可下发的空档」。

### BUG C：铸签整体失败时，每个 thinking 块都去查一次全平台账号

所有铸签源都在冷却（单账号失败后冷却 60 秒）或全部报错时，热路径会一直
判定「需要铸造」，于是每个 thinking 块都起一个 goroutine，每个 goroutine
都跑一次 `accountRepo.ListByPlatform(PlatformAnthropic)`——这张表没有分页上限。
上游一出错，就把错误按「块数 × 请求量」放大成自家数据库的压力，
而且在所有源都冷却时这些查询注定白查。

修法：加 `thinkingSignatureMintFailBackoff = 30s`。整轮铸签失败后 30 秒内
不再尝试；铸成功一次即清除退避。

> 顺带说明一个**不是** bug 的地方：`thinkingSignatureMintFor` 在热路径最前面
> 调 `thinkingSignatureMintSources()`。它只是一次 mutex + 读切片长度就返回，
> 无 IO、无分配，缓存过期时把刷新扔到后台。默认关的用户这条路径成本可忽略。

## 改进

- `rewriteResponseThinkingSignatures` 拆出纯改写函数
  `rewriteResponseBody`，让状态机可以直接单测，不必拼 `SettingService`。
- 前端开关说明原先写「3 秒内取不到可用签名时自动回落」。实际行为是：
  铸签全部在后台、`thinkingSignatureMintTimeout`（10 秒）只约束后台那一发请求，
  **客户端零等待**——池子没热就当场下发本地密钥签名。中英文文案已改正。

## 测试

新增 `thinking_signature_mint_delivery_test.go`（13 条）。关键几条及其语义：

| 用例 | 锁住的语义 |
| --- | --- |
| `TestBuildFakeSignatureMintedSkipsMapping` | 铸签真签下发，且**不**进映射表 |
| `TestRewriteResponseThinkingSignaturesMintedSkipsMapping` | 非流式路径同一条规则 |
| `TestBuildFakeSignatureMintedRejectedFallsBack` | 拿到自家签 → 退回本地签并记账 |
| `TestMintedSignatureSurvivesRestore` | 端到端：铸签签回放不被拒、不记 unknown、一字节不动 |
| `TestLocalSignatureRestoreRoundTrip` | 本地签回放换回上游真签 |
| `TestLocalSignatureContentMismatchRejected` | 换正文 → `content_mismatch` 拒绝 |
| `TestThinkingSignatureMintFailBackoff` | 退避窗口内不起 goroutine（验热路径，不是验 helper） |
| `TestMintDeliveryDisabledKeepsOriginalPath` | 默认关 → 状态机返回 nil，响应体原样 |

每一条都验证过「去掉修复即 FAIL」：

```
去掉 && !minted            → 铸签真签绝不能进映射表——池内复用会导致跨用户正文摘要互撞
                            → 非流式路径同样不能把铸签真签记进映射表
去掉 failBackingOff 闸门   → 退避窗口内不该起铸签 goroutine（那会在后台查一次全平台账号）
```

`go build ./...` 通过；`go test -tags unit ./internal/service/ -run ThinkingSignature` 52 条全绿。

全量 `go test -tags unit ./internal/service/` 有 10 条失败，已用 `git show HEAD:`
取原版代码单独复跑确认为既有失败（`TestGatewayService_AcceptEncodingOnWire`、
`TestMimicBillingUsesOriginalUserAfterSystemMigration`、
`TestAnthropicCompatStreaming_IdleUpstreamEndsWithinInterval` 等），与本版无关。

## 开关

签名替换仍然**默认关闭**，且这一点是结构上保证的：`newThinkingSignatureRewriteState`
在 `!settings.Enabled || Mode != rewrite` 时直接返回 nil，换签、映射、铸签
整条链路一行都不执行，响应体原样透传。

package handler

import (
	"math"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/MACOS-DO/sub4api/internal/pkg/claudeweb"
	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/service"
)

// EstimatedUsageInputCacheWriteFactor 是补记行输入 token 的保险系数。
//
// 为什么需要：估算只能得到「请求体一共多长」，拿不到上游把它切成
// 普通 input / cache_read / cache_write 的比例，而三档单价差很大
// （cache_write 是 input 的 1.25 倍，cache_read 只有它的 0.1 倍）。
// 全部按普通 input 记账时，对「大段缓存写入」的请求会少算 20%。
//
// 对账取数验证（12-08 那 1045 行漏账，按上游真实用量复算）：
//
//	系数 1.00 → 69 行低于上游，最低只到上游的 0.800
//	系数 1.25 → 0 行低于上游，最低恰好 1.000
//	系数 1.30 → 0 行低于上游，最低 1.010
//
// 取 1.25：恰好抵消 cache_write 相对 input 的溢价，是「不低估」的下界。
// 方向要求是「宁可多收不能少收」，所以宁可把这个系数定在上界。
const EstimatedUsageInputCacheWriteFactor = 1.25

// EstimatedUsageOutputTokensFloor 是补记行的输出 token 保底值。
//
// 上游对「已接受」的请求一定按 input 计费；output 部分我们观测不到（流式还没吐出
// usage 就断了）。对账 1045 行里 362 行 output <= 1，取 1 而不是 0，是因为 0 会让
// 成本恒为 0、补记行变成纯装饰。
const EstimatedUsageOutputTokensFloor = 1

// acceptedAttempt 记录一次「上游已经收下请求（回了 2xx 并开始计费），但我们最终
// 没拿到任何 usage」的尝试。
//
// 为什么需要它：上游收到 2xx 意味着它已经开始计费——input_tokens 由上游自己确定，
// 与网关后续是否解析成功无关。但网关一旦在拿到 usage 之前断流/换号/超时，这条请求
// 在我们这边就是零记录，而它在上游的账单上是实打实的一行。对账实测（12-08）：
// 1045 行 / $121.03 全是这个方向——只有上游有、我们没有。漏账方向永远是「我们少收」。
type acceptedAttempt struct {
	Account *service.Account
	Model   string
	Stream  bool
	Start   time.Time
	// Body 是这次尝试真正发往上游的请求体，用于估算 input_tokens。
	// 必须在 Forward 返回后立刻拷贝保存：failover 会复用并改写同一个 body 缓冲区。
	Body []byte
	// WriterBytes 是本次尝试期间写给客户端的字节数。>0 表示流式内容已经吐出去过，
	// 上游一定已经计量，恰恰是最该补记的一类。
	WriterBytes int
}

// buildEstimatedForwardResult 按请求体估算出一条可入账的 ForwardResult。
//
// 估算口径：claudeweb.EstimateRequestTokens 统计 system/instructions/messages/tools
// 的文本量（图片与隐藏内容不计），与 count_tokens 端点用的是同一套规则。
//
// 输入侧再乘 EstimatedUsageInputCacheWriteFactor（1.25）覆盖 cache_write 的溢价。
//
// 为什么宁可高估：漏账的代价是我们白付上游的钱，高估的代价是客户多付一点点。
// 对账数据显示漏账里 182 行带巨大 cache_creation（单行可达 60 万 cache token，
// 上游一次收 $5~6），这类请求的请求体本身就很大，按请求体估算能把大头覆盖住。
func buildEstimatedForwardResult(attempt acceptedAttempt, requestID string) *service.ForwardResult {
	estimatedInput := int(math.Ceil(float64(claudeweb.EstimateRequestTokens(attempt.Body)) * EstimatedUsageInputCacheWriteFactor))
	if estimatedInput < 1 {
		// 请求体解不出来（非 JSON 或空）时也要留一行：上游已接受就是已计费。
		estimatedInput = 1
	}

	duration := time.Duration(0)
	if !attempt.Start.IsZero() {
		duration = time.Since(attempt.Start)
	}

	return &service.ForwardResult{
		RequestID: requestID,
		Usage: service.ClaudeUsage{
			InputTokens:  estimatedInput,
			OutputTokens: EstimatedUsageOutputTokensFloor,
		},
		Model:    attempt.Model,
		Stream:   attempt.Stream,
		Duration: duration,
		// Unmetered 让 buildRecordUsageLog 把 billing_tier 标成 estimated，
		// 便于事后从对账口径里单独统计这批行。
		Unmetered: true,
	}
}

// estimatedUsageRequestID 生成补记行专用的 request_id。
//
// base 用当前请求的 request_id（能对上"这次客户端请求的哪一次尝试"），再拼上账号
// 与尝试序号，保证同一请求多次 failover 各自一行、互不覆盖，也不与成功行撞键。
func estimatedUsageRequestID(c *gin.Context, accountID int64, seq int) string {
	base := ""
	if c != nil && c.Request != nil {
		if requestID, _ := c.Request.Context().Value(ctxkey.RequestID).(string); strings.TrimSpace(requestID) != "" {
			base = strings.TrimSpace(requestID)
		}
		if base == "" {
			base = strings.TrimSpace(c.GetHeader("X-Request-Id"))
		}
	}
	if base == "" {
		base = "noreq"
	}
	return service.EstimatedUsageBillingIDPrefix + base + ":" + formatInt64(accountID) + ":" + formatInt(seq)
}

func formatInt(v int) string {
	return formatInt64(int64(v))
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
)

// 槽路径专用的网关错误码（写在 Anthropic 官方 error envelope 的 error.type /
// error.message 里，客户端可据此判断是槽层问题而不是账号封禁）。
const (
	slotErrTypeOverloaded = "overloaded_error"
	slotErrTypeAPIError   = "api_error"
)

// slotErrorStatus 把 slotkernel 错误映射成 HTTP 状态 + 错误类型 + 机器可读 code。
//
//	ErrKernelDisabled          → 不应走到这里（调用方先用 enabled 判断），按 503 处理
//	ErrNoCapacity / ErrSlotDraining → 503 overloaded_error slot_busy
//	ErrNoBoundProxy            → 503 api_error slot_no_proxy
//	ErrEgressUnhealthy         → 503 api_error slot_egress_degraded
//	ErrVersionMismatch / 其他启动错误 → 502 api_error slot_start_failed
func slotErrorStatus(err error) (status int, errType string, code string, retryAfter int) {
	switch {
	case errors.Is(err, slotkernel.ErrNoCapacity), errors.Is(err, slotkernel.ErrSlotDraining):
		return http.StatusServiceUnavailable, slotErrTypeOverloaded, "slot_busy", 5
	case errors.Is(err, slotkernel.ErrNoBoundProxy):
		return http.StatusServiceUnavailable, slotErrTypeAPIError, "slot_no_proxy", 30
	case errors.Is(err, slotkernel.ErrEgressUnhealthy):
		return http.StatusServiceUnavailable, slotErrTypeAPIError, "slot_egress_degraded", 30
	case errors.Is(err, slotkernel.ErrKernelDisabled):
		return http.StatusServiceUnavailable, slotErrTypeAPIError, "slot_disabled", 30
	default:
		return http.StatusBadGateway, slotErrTypeAPIError, "slot_start_failed", 0
	}
}

// slotSemanticIncompatible 判断一个到达这里的请求为什么不能被槽正确服务。
// 返回空串表示可以走槽；否则返回 HTTP 状态 + 错误类型 + 说明（应回退 HTTP 或报错）。
func slotSemanticIncompatible(body []byte) (status int, errType, message string) {
	reason := slotkernel.SlotIncompatibleReason(body)
	if reason == "" {
		return 0, "", ""
	}
	return http.StatusBadRequest, "invalid_request_error", "slot kernel cannot serve this request (" + reason + "); retry without slot-only features"
}

// trySlotForward 尝试走槽路径。
//
// 返回值语义：
//
//	(handled=true)  槽路径已处理（成功或已写错误响应）——Forward 直接返回 result/err
//	(handled=false) 不走槽（未启用 / 账号不允许 / 无容量且允许 HTTP 回退）——调用方继续 HTTP
//
// 回退判定：TryLease 返回 ErrKernelDisabled / ErrNoCapacity / ErrSlotDraining 且
// http_fallback.enabled 且 on 列表包含对应原因 → 回退 HTTP；否则写 503 slot_busy。
func (s *GatewayService) trySlotForward(ctx context.Context, c *gin.Context, account *Account, parsed *ParsedRequest) (bool, *ForwardResult, error) {
	if s.slotKernel == nil || account == nil || parsed == nil || c == nil {
		return false, nil, nil
	}
	settings := s.slotKernelSettings(ctx)
	if settings == nil || !settings.Enabled {
		return false, nil, nil
	}
	// 账号级模式：默认走槽；只有显式给出 "http" 才强制回退。
	if mode := strings.ToLower(strings.TrimSpace(account.GetExtraString("slot_kernel_mode"))); mode == "http" {
		return false, nil, nil
	}
	if !account.IsOAuth() || account.Platform != PlatformAnthropic {
		return false, nil, nil
	}
	override := slotAccountOverride(account)
	if len(override) > 0 {
		// 账号级覆盖（Account.Extra["slot_kernel"]）可以覆盖 default_mode/容量等。
		merged, merr := slotkernel.MergeSlotKernelSettings(settings, nil, override)
		if merr != nil {
			return false, nil, nil
		}
		settings = &merged.SlotKernelSettings
	}
	body := parsed.Body.Bytes()
	if settings.DefaultMode == "http" {
		return false, nil, nil
	}
	// 请求语义检查：槽内核是真实 CC 进程，只支持纯文本 user 的 /v1/messages。
	if status, errType, message := slotSemanticIncompatible(body); message != "" {
		// 不支持的自定义能力（tools/system/thinking）→ 回退 HTTP 是首选；
		// 但 malformed 请求（reason=invalid_body）直接 400。
		if strings.Contains(message, "invalid_body") {
			writeAnthropicError(c, status, errType, message)
			return true, nil, errors.New("slot request incompatible: invalid body")
		}
		return false, nil, nil
	}

	req := slotkernel.LeaseRequest{
		AccountID:       account.ID,
		Model:           parsed.Model,
		ExtraEnv:        s.slotExtraEnv(ctx, account),
		ClientSessionID: slotClientSessionID(parsed),
		AccountOverride: override,
	}
	if account.Proxy != nil {
		req.ProxyURL = account.Proxy.URL()
	}
	lease, err := s.slotKernel.TryLease(ctx, req)
	if err != nil {
		if s.slotShouldFallbackToHTTP(err, settings) {
			return false, nil, nil
		}
		status, errType, code, retryAfter := slotErrorStatus(err)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		writeAnthropicError(c, status, errType, code)
		return true, nil, fmt.Errorf("slot kernel: %w", err)
	}
	res, ferr := s.forwardViaSlot(ctx, c, lease, parsed)
	return true, res, ferr
}

// slotShouldFallbackToHTTP 按 http_fallback 配置决定某个 TryLease 失败是否回退 HTTP。
func (s *GatewayService) slotShouldFallbackToHTTP(err error, settings *slotkernel.SlotKernelSettings) bool {
	if settings == nil || !settings.HTTPFallback.Enabled {
		return false
	}
	if errors.Is(err, slotkernel.ErrKernelDisabled) {
		return true
	}
	reason := ""
	switch {
	case errors.Is(err, slotkernel.ErrNoCapacity):
		reason = "no_capacity"
	case errors.Is(err, slotkernel.ErrSlotDraining):
		reason = "slot_busy_timeout"
	default:
		return false
	}
	for _, on := range settings.HTTPFallback.On {
		if on == reason {
			return true
		}
	}
	return false
}

// slotKernelSettings 返回槽内核当前生效的全局设置（运行快照，不阻塞）。
func (s *GatewayService) slotKernelSettings(ctx context.Context) *slotkernel.SlotKernelSettings {
	if s.slotKernel == nil {
		return nil
	}
	return s.slotKernel.Provider().GetRuntime(ctx)
}

// slotAccountOverride 取账号级覆盖 JSON（Account.Extra["slot_kernel"]）。
func slotAccountOverride(account *Account) []byte {
	if account == nil || account.Extra == nil {
		return nil
	}
	raw, ok := account.Extra["slot_kernel"]
	if !ok || raw == nil {
		return nil
	}
	if b, ok := raw.([]byte); ok {
		return b
	}
	if str, ok := raw.(string); ok {
		return []byte(str)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	return b
}

// slotClientSessionID 从 metadata.user_id 里取 session_id（CC 每个会话固定），
// 取不到则用空串（不续会话）。
func slotClientSessionID(parsed *ParsedRequest) string {
	if parsed == nil || parsed.MetadataUserID == "" {
		return ""
	}
	if pu := ParseMetadataUserID(parsed.MetadataUserID); pu != nil {
		return pu.SessionID
	}
	return ""
}

// slotExtraEnv 构造槽进程需要的上游地址/凭据环境变量。
// 注意：这些键要生效必须同时出现在 process.env_allow 白名单里（BuildSlotEnv 只收白名单键）。
func (s *GatewayService) slotExtraEnv(ctx context.Context, account *Account) map[string]string {
	env := map[string]string{}
	baseURL := ""
	if account != nil && account.IsCustomBaseURLEnabled() {
		baseURL = strings.TrimSpace(account.GetCustomBaseURL())
	}
	if baseURL == "" {
		baseURL = s.slotDefaultBaseURL()
	}
	if baseURL != "" {
		env["ANTHROPIC_BASE_URL"] = baseURL
	}
	if account != nil {
		if token := strings.TrimSpace(account.GetCredential("access_token")); token != "" {
			env["ANTHROPIC_AUTH_TOKEN"] = token
		}
	}
	// 用 OAuth token 直连或自建 base 时，真 CC 走 firstParty 语义（带 billing/cch）。
	env["_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL"] = "1"
	return env
}

// slotDefaultBaseURL 是槽进程未配自定义 base 时用的上游地址。
func (s *GatewayService) slotDefaultBaseURL() string {
	return "https://api.anthropic.com"
}

// forwardViaSlot 用槽租约执行一次 /v1/messages：把 Anthropic 请求体转成 stdin 帧
// 发给真 CC 进程，再把 stdout 的 stream-json 事件桥接回 Anthropic SSE（或聚合 JSON）。
func (s *GatewayService) forwardViaSlot(ctx context.Context, c *gin.Context, lease *slotkernel.Lease, parsed *ParsedRequest) (*ForwardResult, error) {
	start := time.Now()
	sessionID := lease.Slot.Proc.SessionID()
	frames, err := slotkernel.AnthropicBodyToStdinFrames(parsed.Body.Bytes(), sessionID)
	if err != nil {
		lease.Release()
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "slot kernel: "+err.Error())
		return nil, fmt.Errorf("slot kernel: build stdin frames: %w", err)
	}

	stream := parsed.Stream
	state := &slotkernel.BridgeState{}
	model := parsed.Model

	flusher, _ := c.Writer.(http.Flusher)
	var wroteHeader bool
	writeHeaderOnce := func() {
		if wroteHeader {
			return
		}
		wroteHeader = true
		MarkResponseCommitted(c)
		if stream {
			c.Header("Content-Type", "text/event-stream")
			c.Header("Cache-Control", "no-cache")
			c.Header("Connection", "keep-alive")
			c.Header("X-Accel-Buffering", "no")
		} else {
			c.Header("Content-Type", "application/json")
		}
		c.Writer.WriteHeader(http.StatusOK)
	}
	writer := slotkernel.SSEWriterFunc(func(event string, data []byte) error {
		writeHeaderOnce()
		return slotkernel.WriteSSETo(c.Writer, event, data)
	})

	if err := lease.SendFrames(frames); err != nil {
		s.slotKernel.RecordRequestOutcome("error")
		lease.Recycle()
		writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot send failed")
		return nil, fmt.Errorf("slot kernel: send frame: %w", err)
	}

	events := lease.Events()
	done := lease.Done()
	timeout := s.slotRequestTimeout(ctx)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	firstToken := (*int)(nil)
	gotResult := false
	gotAny := false

	recordFirst := func() {
		if firstToken == nil {
			ms := int(time.Since(start).Milliseconds())
			firstToken = &ms
		}
	}

loop:
	for {
		select {
		case <-ctx.Done():
			// 客户端断开：不杀进程，只放弃本次读取并把槽归还。
			s.slotKernel.RecordRequestOutcome("canceled")
			lease.Release()
			return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken, ClientDisconnect: true}, ctx.Err()
		case <-timer.C:
			s.slotKernel.RecordRequestOutcome("timeout")
			lease.Recycle()
			if wroteHeader {
				// 已经开始写 SSE：发一条 error 事件终止流。
				_ = writer("error", []byte(`{"type":"error","error":{"type":"api_error","message":"slot_timeout"}}`))
			} else {
				writeAnthropicError(c, http.StatusGatewayTimeout, slotErrTypeAPIError, "slot_timeout")
			}
			return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start)}, errors.New("slot kernel: slot timeout")
		case procErr, ok := <-done:
			if !ok {
				done = nil
				if !gotResult && !gotAny {
					break loop
				}
			}
			if procErr != nil && !gotResult {
				s.slotKernel.RecordRequestOutcome("error")
				lease.Recycle()
				if wroteHeader {
					_ = writer("error", []byte(`{"type":"error","error":{"type":"api_error","message":"slot_crashed"}}`))
				} else {
					writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_crashed")
				}
				return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start)}, fmt.Errorf("slot kernel: process exited: %w", procErr)
			}
			done = nil
			if gotResult {
				break loop
			}
		case ev, ok := <-events:
			if !ok {
				events = nil
				if !gotResult && !gotAny {
					break loop
				}
				continue
			}
			gotAny = true
			recordFirst()
			state.AggregateCollect(ev)
			if stream {
				if err := slotkernel.Bridge(ev, writer, state); err != nil {
					lease.Recycle()
					return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}, err
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if ev.Type == "result" {
				gotResult = true
				if ev.IsError {
					// CC 侧 is_error（例如上游 429/529）：
					// 流式已由 Bridge 写成 SSE error 事件；非流式要把同一条错误写成 JSON 错误体，
					// 否则客户端只能拿到 handler 兜底的 502 upstream_error。
					if !stream {
						_, err := state.NonStreamingResponse(model)
						var sre *slotkernel.SlotResultError
						if errors.As(err, &sre) {
							status := http.StatusBadGateway
							if len(sre.APIErrorStatus) > 0 {
								var parsed int
								if jerr := json.Unmarshal(sre.APIErrorStatus, &parsed); jerr == nil && parsed >= 400 && parsed < 600 {
									status = parsed
								}
							}
							writeAnthropicError(c, status, sre.Type, sre.Message)
						} else {
							writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_error")
						}
					}
					s.slotKernel.RecordRequestOutcome("error")
					lease.Release()
					return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken, Usage: slotUsageFromState(state)}, fmt.Errorf("slot kernel: cc result error: %s", ev.Subtype)
				}
			}
		}
		if gotResult {
			break loop
		}
	}

	if !gotAny {
		s.slotKernel.RecordRequestOutcome("error")
		lease.Recycle()
		writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_crashed")
		return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start)}, errors.New("slot kernel: no events from slot process")
	}

	// 记录续会话记录（--resume 用）。
	if state.SessionID != "" {
		lease.RecordSession(ctx, state.SessionID)
	}

	usage := slotUsageFromState(state)
	if !stream {
		payload, err := state.NonStreamingResponse(model)
		if err != nil {
			lease.Release()
			var sre *slotkernel.SlotResultError
			if errors.As(err, &sre) {
				status := http.StatusBadGateway
				if len(sre.APIErrorStatus) > 0 {
					var parsed int
					if jerr := json.Unmarshal(sre.APIErrorStatus, &parsed); jerr == nil && parsed >= 400 && parsed < 600 {
						status = parsed
					}
				}
				writeAnthropicError(c, status, sre.Type, sre.Message)
			} else {
				writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_error")
			}
			return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: false, Duration: time.Since(start), FirstTokenMs: firstToken, Usage: usage}, err
		}
		writeHeaderOnce()
		_, _ = c.Writer.Write(payload)
	}

	s.slotKernel.RecordRequestOutcome("ok")
	lease.Release()
	result := &ForwardResult{
		RequestID:    state.SessionID,
		Model:        model,
		Usage:        usage,
		Stream:       stream,
		Duration:     time.Since(start),
		FirstTokenMs: firstToken,
	}
	return result, nil
}

// slotUsageFromState 把 BridgeState 里的 token 计数映射到 ClaudeUsage。
func slotUsageFromState(state *slotkernel.BridgeState) ClaudeUsage {
	if state == nil {
		return ClaudeUsage{}
	}
	return ClaudeUsage{
		InputTokens:              state.InputTokens,
		OutputTokens:             state.OutputTokens,
		CacheCreationInputTokens: state.CacheCreationInputTokens,
		CacheReadInputTokens:     state.CacheReadInputTokens,
		CacheCreation5mTokens:    state.CacheCreation5mTokens,
		CacheCreation1hTokens:    state.CacheCreation1hTokens,
	}
}

// slotRequestTimeout 取槽请求超时（priority: capacity.queue_timeout_seconds，兜底 120s，
// 至少 15s；0 表示不设上限 → 这里统一给上限防泄漏）。
func (s *GatewayService) slotRequestTimeout(ctx context.Context) time.Duration {
	base := 120 * time.Second
	if settings := s.slotKernelSettings(ctx); settings != nil && settings.Capacity.QueueTimeoutSeconds > 0 {
		base = time.Duration(settings.Capacity.QueueTimeoutSeconds) * time.Second
		if base < 15*time.Second {
			base = 15 * time.Second
		}
	}
	return base
}

// recordSlotWireSample 按 wire 配置采样一条出站观测写入漂移环（M4 P2-08）。
// 只记标签/头名，不记头值或 prompt 文本。
func (s *GatewayService) recordSlotWireSample(account *Account, body []byte, headers http.Header) {
	if s == nil || s.slotKernel == nil || account == nil || headers == nil {
		return
	}
	settings := s.slotKernelSettings(context.Background())
	if settings == nil || !settings.Wire.CaptureEnabled || settings.Wire.SampleRate <= 0 {
		return
	}
	if settings.Wire.SampleRate < 1 && rand.Float64() > settings.Wire.SampleRate {
		return
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, strings.ToLower(k))
	}
	var betas []string
	for _, v := range headers.Values("anthropic-beta") {
		for _, tok := range strings.Split(v, ",") {
			if tok = strings.TrimSpace(tok); tok != "" {
				betas = append(betas, tok)
			}
		}
	}
	model := ""
	if m, ok := headers["x-model"]; ok && len(m) > 0 {
		model = m[0]
	}
	s.slotKernel.WireSampleFromBody(account.ID, model, body, names, betas)
}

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

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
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
	case errors.Is(err, slotkernel.ErrSafetyReportFailed):
		return http.StatusServiceUnavailable, slotErrTypeAPIError, "slot_safety_report_unmet", 30
	case errors.Is(err, slotkernel.ErrKernelDisabled):
		return http.StatusServiceUnavailable, slotErrTypeAPIError, "slot_disabled", 30
	default:
		return http.StatusBadGateway, slotErrTypeAPIError, "slot_start_failed", 0
	}
}

// isSlotTurnInvalidBody 判断 ParseSlotTurn 的错误是「请求本身非法」还是「暂不能桥接」。
// 非法请求直接 400；非文本内容等不能桥接的返回 false，由调用方回退 HTTP。
func isSlotTurnInvalidBody(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, k := range []string{"invalid request body", "not a JSON object", "request has no messages"} {
		if strings.Contains(msg, k) {
			return true
		}
	}
	return false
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
	// G13: group-level override (setting slot_kernel_group_overrides keyed by
	// the API key's group id) sits between the global settings and the
	// per-account Extra["slot_kernel"] override.
	groupOverride := s.slotKernelGroupOverride(ctx, getOpenAIGroupIDFromContext(c))
	if len(groupOverride) > 0 || len(override) > 0 {
		merged, merr := slotkernel.MergeSlotKernelSettings(settings, groupOverride, override)
		if merr != nil {
			return false, nil, nil
		}
		settings = &merged.SlotKernelSettings
	}
	body := parsed.Body.Bytes()
	if settings.DefaultMode == "http" {
		return false, nil, nil
	}
	// 请求语义检查（SDK MCP 桥）：tools/system/thinking/tool_result 都能桥接；
	// 只有不可桥接的内容（图像等）或无法解析的请求在这里被挡住。
	turn, terr := slotkernel.ParseSlotTurn(body)
	if terr != nil {
		if isSlotTurnInvalidBody(terr) {
			writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "slot kernel: "+terr.Error())
			return true, nil, fmt.Errorf("slot kernel: invalid request body: %w", terr)
		}
		// 非文本内容（image 等）不能桥接 → 回退 HTTP。
		return false, nil, nil
	}

	// system/tools/model 指纹变了（同一进程第二次 initialize 不会重新应用 systemPrompt，
	// 见 2.1.353 实测）→ 丢弃旧进程，让本次请求冷启（会话存储有记录时会 --resume）。
	if existing := s.slotKernel.GetSlot(account.ID); existing != nil && turn != nil {
		if m := existing.MCP(); m != nil && m.InitializedHash() != "" && m.InitializedHash() != turn.Hash && !m.HasPending() {
			_ = s.slotKernel.SlotAction(ctx, existing.ID, "stop")
		}
	}

	if settings.Crag != nil && settings.Crag.Enabled {
		// crag 开启时这是唯一的槽后端：声明 handled=false 表示「该请求不归原生内核管」
		// （参数超出内核能力 / 原生轮次容量满且 http_fallback 允许），必须直接回落到
		// HTTP 上游，绝不能再落进 M1 常驻槽 —— 否则同一请求会在两种内核语义之间漂移。
		handled, res, cerr := s.tryCragForward(ctx, c, account, parsed, settings, turn, body)
		if handled {
			return true, res, cerr
		}
		return false, nil, nil
	}

	// 旧 M1 槽解析器（ParseSlotTurn）只读取 model/system/tools/thinking/messages，
	// temperature/top_p/tool_choice/mcp_servers 等参数会被静默忽略。这里复用 crag
	// 的参数白名单：出现内核无法兑现的参数时显式回退 HTTP 上游，不静默丢参。
	// 采样/工具控制类参数（temperature/top_p/top_k/tool_choice/stop_sequences/
	// service_tier）由 CRAG 内核经 CLAUDE_CODE_EXTRA_BODY 透传，常驻槽兑现不了，
	// 同样回退 HTTP。
	if slotOpts, perr := cragkernel.ParseRequestOptions(body); perr != nil || slotOpts.HasExtraBody() {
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
	if turn != nil && !turn.HasText && len(turn.ToolResults) > 0 && !lease.Slot.MCP().HasPending() {
		// 纯 tool_result 但槽上没有挂起的调用（网关重启/换槽后）：槽无法认领 → HTTP 兜底。
		lease.Release()
		return false, nil, nil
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
// 发给真 CC 进程（SDK MCP 桥：tools/system/thinking 经控制帧下发，tool_result 经
// MCP tools/call 的 control_response 回传），再把 stdout 的 stream-json 事件桥接回
// Anthropic SSE（或聚合 JSON）。
func (s *GatewayService) forwardViaSlot(ctx context.Context, c *gin.Context, lease *slotkernel.Lease, parsed *ParsedRequest) (*ForwardResult, error) {
	start := time.Now()
	sessionID := lease.Slot.Proc.SessionID()
	turn, err := slotkernel.ParseSlotTurn(parsed.Body.Bytes())
	if err != nil {
		lease.Release()
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "slot kernel: "+err.Error())
		return nil, fmt.Errorf("slot kernel: parse request: %w", err)
	}
	mcp := lease.Slot.MCP()

	// 准备要下发的控制帧：
	//   ① 答复上一轮挂起的 tools/call（本轮请求带回了 tool_result）
	//   ② initialize（system+tools+model 指纹变了才重发）
	//   ③ thinking 预算变化（enabled→budget / disabled→0 / adaptive→null 复位）
	//   ④ user 文本帧（tool_result 不塞 user 帧，走 ① 的 control_response）
	var frames [][]byte
	for _, p := range mcp.Pending() {
		if r, ok := turn.ToolResultFor(p.ToolUseID); ok {
			f, ferr := slotkernel.MCPToolCallReply(p, r)
			if ferr != nil {
				lease.Recycle()
				writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_bridge_error")
				return nil, fmt.Errorf("slot kernel: build mcp tool reply: %w", ferr)
			}
			frames = append(frames, f)
		} else {
			f, ferr := slotkernel.MCPToolCallErrorReply(p, -32000, "missing tool result for "+p.ToolUseID)
			if ferr != nil {
				lease.Recycle()
				writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_bridge_error")
				return nil, fmt.Errorf("slot kernel: build mcp tool error reply: %w", ferr)
			}
			frames = append(frames, f)
		}
		mcp.DropPending(p.ControlRequestID)
	}
	if mcp.InitializedHash() != turn.Hash {
		f, ferr := slotkernel.BuildInitializeFrame(slotkernel.NewControlRequestID("init"), turn, turn.Tools)
		if ferr != nil {
			lease.Recycle()
			writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_bridge_error")
			return nil, fmt.Errorf("slot kernel: build initialize frame: %w", ferr)
		}
		frames = append(frames, f)
		mcp.MarkInitialized(turn.Hash, turn.Tools)
	}
	if key := turn.ThinkingKey(); key != mcp.ThinkingKey() {
		if key == "" {
			if f, ferr := slotkernel.BuildResetThinkingFrame(slotkernel.NewControlRequestID("think")); ferr == nil && f != nil {
				frames = append(frames, f)
			}
		} else {
			f, ferr := slotkernel.BuildSetThinkingFrame(slotkernel.NewControlRequestID("think"), turn)
			if ferr != nil {
				lease.Recycle()
				writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_bridge_error")
				return nil, fmt.Errorf("slot kernel: build thinking frame: %w", ferr)
			}
			if f != nil {
				frames = append(frames, f)
			}
		}
		mcp.SetThinkingKey(key)
	}
	if turn.HasText {
		f, ferr := slotkernel.BuildUserFrame(sessionID, turn.Text, nil)
		if ferr != nil {
			lease.Recycle()
			writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_bridge_error")
			return nil, fmt.Errorf("slot kernel: build user frame: %w", ferr)
		}
		frames = append(frames, f)
	}
	if len(frames) == 0 {
		lease.Release()
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "slot kernel: nothing to send for this request")
		return nil, errors.New("slot kernel: nothing to send for this request")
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
	awaitingClient := false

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
			if ev.Type == "control_request" {
				req, isCtrl := slotkernel.ParseControlRequest(ev.Raw)
				if !isCtrl {
					continue
				}
				out, pendingCall, herr := slotkernel.HandleControlRequest(req, mcp)
				if herr != nil {
					s.slotKernel.RecordRequestOutcome("error")
					lease.Recycle()
					if wroteHeader {
						_ = writer("error", []byte(`{"type":"error","error":{"type":"api_error","message":"slot_bridge_error"}}`))
					} else {
						writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot_bridge_error")
					}
					return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}, fmt.Errorf("slot kernel: handle control request: %w", herr)
				}
				if pendingCall != nil {
					if r, ok := turn.ToolResultFor(pendingCall.ToolUseID); ok {
						// 本轮请求已经带了这条调用的结果：立刻答复，不挂起。
						if f, ferr := slotkernel.MCPToolCallReply(pendingCall, r); ferr == nil {
							out = append(out, f)
						}
					} else {
						// 客户端要等下一次 HTTP 请求才带回 tool_result：登记挂起，本轮到此结束。
						mcp.AddPending(pendingCall)
						awaitingClient = true
					}
				}
				if len(out) > 0 {
					if serr := lease.SendFrames(out); serr != nil {
						s.slotKernel.RecordRequestOutcome("error")
						lease.Recycle()
						if wroteHeader {
							_ = writer("error", []byte(`{"type":"error","error":{"type":"api_error","message":"slot_crashed"}}`))
						} else {
							writeAnthropicError(c, http.StatusBadGateway, slotErrTypeAPIError, "slot send failed")
						}
						return &ForwardResult{RequestID: state.SessionID, Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}, fmt.Errorf("slot kernel: send control frame: %w", serr)
					}
				}
				if awaitingClient {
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

	if !gotAny && !awaitingClient {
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
		UsageComplete:            state.UsageComplete(),
		UsageMissing:             state.UsageMissingFields(),
	}
}

// slotRequestTimeout 取槽请求超时（G13：capacity.turn_timeout_seconds，未设时
// 兼容旧字段 capacity.queue_timeout_seconds，兜底 120s，至少 15s）。
func (s *GatewayService) slotRequestTimeout(ctx context.Context) time.Duration {
	if settings := s.slotKernelSettings(ctx); settings != nil {
		return settings.Capacity.EffectiveTurnTimeout()
	}
	return (slotkernel.SlotCapacity{}).EffectiveTurnTimeout()
}

// slotKernelGroupOverride returns the raw group-level slot kernel override
// configured in settings key slot_kernel_group_overrides (JSON object keyed by
// group id), or nil when absent. Failures are treated as "no override".
func (s *GatewayService) slotKernelGroupOverride(ctx context.Context, groupID int64) []byte {
	if s == nil || s.settingService == nil || groupID <= 0 {
		return nil
	}
	return s.settingService.SlotKernelGroupOverride(ctx, groupID)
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

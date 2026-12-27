package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/cragkernel"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/gin-gonic/gin"
)

// cragKernelFor 返回（惰性创建）逐轮原生 CC 内核。账本 TTL 取 crag.continuation_ttl_seconds。
func (s *GatewayService) cragKernelFor(settings *slotkernel.SlotKernelSettings) *cragkernel.Kernel {
	s.cragMu.Lock()
	defer s.cragMu.Unlock()
	if s.cragKernel == nil {
		ttl := 30 * time.Minute
		if settings != nil && settings.Crag != nil && settings.Crag.ContinuationTTLSeconds > 0 {
			ttl = time.Duration(settings.Crag.ContinuationTTLSeconds) * time.Second
		}
		s.cragKernel = cragkernel.NewKernel(s.slotKernel, ttl)
		return s.cragKernel
	}
	if settings != nil && settings.Crag != nil && settings.Crag.ContinuationTTLSeconds > 0 {
		s.cragKernel.Ledger().SetTTL(time.Duration(settings.Crag.ContinuationTTLSeconds) * time.Second)
	}
	return s.cragKernel
}

// CragWorkload 返回 CRAG 内核的实时工作量快照（内核尚未创建时返回空快照）。
// 只读，不触发内核创建。
func (s *GatewayService) CragWorkload() cragkernel.WorkloadSnapshot {
	empty := cragkernel.WorkloadSnapshot{Accounts: []cragkernel.WorkloadAccount{}}
	if s == nil {
		return empty
	}
	s.cragMu.Lock()
	k := s.cragKernel
	s.cragMu.Unlock()
	if k == nil {
		return empty
	}
	return k.Workload()
}

// cragTenant 返回 crag 续接账本 / transcript 快照的隔离键：
//   - 调用方带着已认证的 API Key 时是 "key:<APIKeyID>"：同一把 key 的续接轮
//     即使被调度到同组另一台上游账号（粘性未命中、故障切换、负载再平衡）也能
//     在账本里找到上一轮的 handoff 与快照；
//   - 没有 key 身份（内核单测直连、无鉴权上下文）时退回 "acct:<账号ID>"。
//
// 隔离边界因此是「调用方身份」而不是「某一台上游账号」：跨 key 一律
// 502 native_handoff_conflict，不同账号之间不再互相拒绝。
func cragTenant(parsed *ParsedRequest, account *Account) string {
	if parsed != nil && parsed.SessionContext != nil && parsed.SessionContext.APIKeyID > 0 {
		return cragkernel.KeyTenant(parsed.SessionContext.APIKeyID)
	}
	if account == nil {
		return ""
	}
	return cragkernel.AccountTenant(account.ID)
}

// cragSessionSeed 是 crag 派生会话键的种子：租户 + 客户端上下文区分因子 +
// 首条用户文本。三者在一个会话的所有轮次里都不变（对话只在尾部追加）。
func cragSessionSeed(tenant string, parsed *ParsedRequest, body []byte) string {
	return tenant + "::" + sessionContextDiscriminator(parsed.SessionContext) + "::" + extractFirstUserText(body)
}

// cragSessionKey 返回 crag 内核的会话键：
//   - 有 metadata.user_id.session_id 时直接用它（CC 每个会话固定，跨轮稳定）；
//   - 没有时用 "gh:" + 稳定派生 hash（租户 + 会话上下文区分因子 + 首条用户文本）。
//     首条用户文本在后续续接轮里仍出现在 messages 历史中，所以跨轮稳定，
//     同一会话的纯文本续轮与 tool_result 续轮落到同一 key（快照/账本会话校验可用）。
func cragSessionKey(s *GatewayService, parsed *ParsedRequest, account *Account, body []byte) string {
	if key := slotClientSessionID(parsed); key != "" {
		return key
	}
	if parsed == nil || account == nil {
		return ""
	}
	return "gh:" + s.hashContent(cragSessionSeed(cragTenant(parsed, account), parsed, body))
}

// cragPromptSpec 返回该请求使用的 prompt_spec v1：
//   - 预设默认取 persona_preset（默认 official_full）；
//   - 管理端 crag.custom_blocks 覆盖 custom 预设的 harness 块；
//   - 管理端 crag.caller_system_policy（preserve 默认 | replace）覆盖调用方
//     system 块的处置策略。
func cragPromptSpec(settings *slotkernel.SlotKernelSettings, preset cragkernel.PersonaPreset) *cragkernel.PromptSpec {
	spec := cragkernel.PromptSpecForPreset(preset)
	if settings == nil || settings.Crag == nil {
		return spec
	}
	if len(settings.Crag.CustomBlocks) > 0 {
		spec.CustomBlocks = make([]cragkernel.CustomBlock, 0, len(settings.Crag.CustomBlocks))
		for _, b := range settings.Crag.CustomBlocks {
			spec.CustomBlocks = append(spec.CustomBlocks, cragkernel.CustomBlock{Type: "text", Text: b.Text})
		}
	}
	if settings.Crag.CallerSystemPolicy != "" {
		spec.CallerSystem.Policy = settings.Crag.CallerSystemPolicy
	}
	if settings.Crag.NativeToolsMode != "" {
		spec.NativeToolsMode = settings.Crag.NativeToolsMode
	}
	return spec
}

// tryCragForward 走逐轮原生 CC 内核（crag）路径。
//
// 与 M1 槽路径的差别：每个调用方轮次都是独立原生 claude 进程；工具调用通过
// native_handoff 状态机交还调用方，下一轮用续接账本（tenant/tool_use_id/TTL/
// 反重放）校验 tool_result 后在新进程里继续；不再依赖进程内 pending 状态。
//
// 返回 handled=false 表示请求参数超出原生内核能力（显式回退 HTTP，不静默丢参）。
func (s *GatewayService) tryCragForward(ctx context.Context, c *gin.Context, account *Account, parsed *ParsedRequest, settings *slotkernel.SlotKernelSettings, turn *slotkernel.SlotTurn, body []byte) (bool, *ForwardResult, error) {
	opts, perr := cragkernel.ParseRequestOptions(body)
	if perr != nil {
		if errors.Is(perr, cragkernel.ErrUnsupportedParam) {
			// 显式回退：不支持的参数（temperature/top_p/tool_choice/...）走 HTTP 上游。
			return false, nil, nil
		}
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", "crag kernel: "+perr.Error())
		return true, nil, perr
	}
	if turn != nil && (turn.ToolResultNonText || turn.SystemNonText || turn.HistoryNonText) {
		// 原生内核的 SDK MCP 桥只承载纯文本 tool_result / system / 历史块（非文本
		// 块会被占位符替换或丢弃）。这类请求显式回退 HTTP 上游，保留图像等原始
		// 内容，不静默丢数据。
		return false, nil, nil
	}
	if turn != nil && len(turn.NonBridgeableTools) > 0 {
		// G2: provider-managed tools (web_search_*, code_execution_*, bash_*,
		// ...) and tools without an input_schema cannot be honoured by the SDK
		// MCP bridge. Reject explicitly instead of fabricating an empty object
		// schema and bridging a server-side tool as a caller function.
		msg := "crag kernel: tools not bridgeable through native transport: " + strings.Join(turn.NonBridgeableTools, ", ")
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", msg)
		return true, nil, errors.New(msg)
	}
	// G11: CRAG persona canary (same controller/bucket/auto-trip as the mimic
	// template canary). When the account falls in the candidate bucket and the
	// canary candidate is a CRAG persona object, this turn's persona_preset /
	// custom_blocks / caller_system_policy come from the candidate template;
	// otherwise the operator settings stand.
	settings = s.cragApplyCanary(account.ID, settings)
	kernel := s.cragKernelFor(settings)
	preset := cragkernel.PresetOfficialFull
	if settings.Crag != nil && settings.Crag.PersonaPreset != "" {
		preset = cragkernel.PersonaPreset(settings.Crag.PersonaPreset)
	}
	spec := cragPromptSpec(settings, preset)
	// Hidden injection (ON by default; crag.usage_passthrough_presets[preset]
	// == false opts a preset out): deduct the injected persona tokens from
	// client-visible usage and mask injected persona text out of the response
	// stream/body. Official CC clients are exempt (see cragPersonaHideEnabledFor).
	hide := cragResolvePersonaHide(ctx, c, settings, preset, spec, turn)
	// G5: per-model shaping — the kernel parse already applied the model table
	// (thinking mode conversion, max_tokens default/cap). Apply the shaped
	// thinking onto the turn handed to the native CLI, and default effort for
	// non-official callers when the caller omitted output_config.effort.
	shapedTurn := turn
	if turn != nil {
		cp := *turn
		cp.ThinkingType = opts.ThinkingType
		cp.ThinkingMax = opts.ThinkingMax
		shapedTurn = &cp
	}
	effort := opts.Effort
	if effort == "" && opts.EffortDefault != "" && !IsClaudeCodeClient(ctx) {
		effort = opts.EffortDefault
	}
	req := &cragkernel.TurnRequest{
		Settings:    settings,
		AccountID:   account.ID,
		Tenant:      cragTenant(parsed, account),
		Model:       parsed.Model,
		SessionKey:  cragSessionKey(s, parsed, account, body),
		ExtraEnv:    s.slotExtraEnv(ctx, account),
		PromptSpec:  spec,
		Preset:      preset,
		Turn:        shapedTurn,
		MaxTokens:   opts.MaxTokens,
		Effort:      effort,
		ExtraBody:   opts.ExtraBody,
		EchoedTools: cragkernel.ExtractEchoedToolUses(body),
	}
	if account.Proxy != nil {
		req.ProxyURL = account.Proxy.URL()
	}

	stream := parsed.Stream
	model := parsed.Model
	start := time.Now()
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
	rawWriter := slotkernel.SSEWriterFunc(func(event string, data []byte) error {
		writeHeaderOnce()
		return slotkernel.WriteSSETo(c.Writer, event, data)
	})
	pmWriter, writer := cragHiddenSSEWriter(hide, rawWriter)
	outState := &slotkernel.BridgeState{}
	firstToken := (*int)(nil)
	emit := func(ev slotkernel.StreamEvent) error {
		if firstToken == nil {
			ms := int(time.Since(start).Milliseconds())
			firstToken = &ms
		}
		if !stream {
			return nil
		}
		if err := slotkernel.Bridge(ev, writer, outState); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	res, err := kernel.Submit(ctx, req, emit)
	// Only touch the masker/HTTP stream when an SSE byte was actually written:
	// before-header failures (handoff 409/502, no capacity, timeout) must let
	// writeCragError choose the HTTP status, and gin's Flush() would otherwise
	// commit a 200 header prematurely.
	if pmWriter != nil && wroteHeader {
		// Flush any held-back tail of the SSE masker (idempotent when the
		// message_stop/error path already flushed it).
		_ = pmWriter.FlushAll()
		if flusher != nil {
			flusher.Flush()
		}
	}
	if err != nil {
		// Native-turn capacity is the one crag failure that may fall back to the
		// HTTP upstream (http_fallback.enabled + on contains no_capacity). The
		// capacity check runs before any process is started or byte is written,
		// and Submit already Rollback()'d a claimed handoff, so the HTTP path can
		// retry the same request safely. Handoff/validation errors never fall back.
		if !wroteHeader && errors.Is(err, slotkernel.ErrNoCapacity) && s.slotShouldFallbackToHTTP(err, settings) {
			return false, nil, nil
		}
		// G14/G7: the native CLI was aborted because the upstream answered an
		// API call with status >= 400. Before any byte is committed, route the
		// failure through the normal Claude OAuth failover path so the client
		// gets the mapped 429/529 (Retry-After, x-should-retry) instead of a
		// 2-minute timeout. After the SSE headers were committed, report the
		// failure as an in-stream error frame (writeCragError).
		var abortErr *cragkernel.UpstreamAbortError
		if errors.As(err, &abortErr) && abortErr.StatusCode >= 400 && !wroteHeader {
			failure := s.handleClaudeOAuthFailure(ctx, c, account, abortErr.StatusCode, abortErr.Header, abortErr.Body, model, "failover")
			s.slotKernel.RecordRequestOutcome("error")
			return true, nil, failure
		}
		return true, s.writeCragError(c, writer, &wroteHeader, stream, model, start, firstToken, err), err
	}

	state := res.State
	if state == nil {
		state = outState
	}
	usage := cragHideClaudeUsage(hide, slotUsageFromState(state))
	requestID := state.SessionID
	if requestID == "" {
		requestID = res.NativeSessionID
	}

	// native_handoff：工具调用轮已完成，工具执行归调用方。流式事件已经由 emit
	// 写出（含 message_stop）；非流式在这里补写 JSON 响应（含 tool_use 块）。
	if res.Handoff {
		if !stream {
			payload, nerr := state.NonStreamingResponse(model)
			if nerr == nil {
				payload = cragMaskAndHidePayload(hide, payload)
			}
			if nerr != nil {
				s.slotKernel.RecordRequestOutcome("error")
				return true, &ForwardResult{RequestID: requestID, Model: model, Stream: false, Duration: time.Since(start), FirstTokenMs: firstToken, Usage: usage}, nerr
			}
			writeHeaderOnce()
			_, _ = c.Writer.Write(payload)
		}
		s.slotKernel.RecordRequestOutcome("ok")
		return true, &ForwardResult{
			RequestID:    requestID,
			Model:        model,
			Usage:        usage,
			Stream:       stream,
			Duration:     time.Since(start),
			FirstTokenMs: firstToken,
		}, nil
	}
	if state.IsError && !res.Handoff {
		if stream {
			// Bridge 已经把 error 事件写进流；这里只需收尾。
			s.slotKernel.RecordRequestOutcome("error")
			return true, &ForwardResult{RequestID: requestID, Model: model, Stream: true, Duration: time.Since(start), FirstTokenMs: firstToken, Usage: usage}, fmt.Errorf("crag kernel: native result error: %s", state.ErrorSubtype)
		}
		if _, nerr := state.NonStreamingResponse(model); nerr != nil {
			var sre *slotkernel.SlotResultError
			status := http.StatusBadGateway
			errType := slotErrTypeAPIError
			msg := "crag_error"
			if errors.As(nerr, &sre) {
				status, errType, msg = cragResultStatus(sre)
			}
			writeAnthropicError(c, status, errType, msg)
		}
		s.slotKernel.RecordRequestOutcome("error")
		return true, &ForwardResult{RequestID: requestID, Model: model, Stream: false, Duration: time.Since(start), FirstTokenMs: firstToken, Usage: usage}, fmt.Errorf("crag kernel: native result error: %s", state.ErrorSubtype)
	}
	if !stream {
		payload, nerr := state.NonStreamingResponse(model)
		if nerr != nil {
			var sre *slotkernel.SlotResultError
			status := http.StatusBadGateway
			errType := slotErrTypeAPIError
			msg := "crag_error"
			if errors.As(nerr, &sre) {
				status, errType, msg = cragResultStatus(sre)
			}
			writeAnthropicError(c, status, errType, msg)
			s.slotKernel.RecordRequestOutcome("error")
			return true, &ForwardResult{RequestID: requestID, Model: model, Stream: false, Duration: time.Since(start), FirstTokenMs: firstToken, Usage: usage}, nerr
		}
		payload = cragMaskAndHidePayload(hide, payload)
		writeHeaderOnce()
		_, _ = c.Writer.Write(payload)
	}
	s.slotKernel.RecordRequestOutcome("ok")
	return true, &ForwardResult{
		RequestID:    requestID,
		Model:        model,
		Usage:        usage,
		Stream:       stream,
		Duration:     time.Since(start),
		FirstTokenMs: firstToken,
	}, nil
}

func cragResultStatus(sre *slotkernel.SlotResultError) (status int, errType, message string) {
	status = http.StatusBadGateway
	if len(sre.APIErrorStatus) > 0 {
		var parsed int
		if jerr := json.Unmarshal(sre.APIErrorStatus, &parsed); jerr == nil && parsed >= 400 && parsed < 600 {
			status = parsed
		}
	}
	return status, sre.Type, sre.Message
}

// writeCragError 把内核错误写成 HTTP/SSE 错误响应。
func (s *GatewayService) writeCragError(c *gin.Context, writer slotkernel.SSEWriter, wroteHeader *bool, stream bool, model string, start time.Time, firstToken *int, err error) *ForwardResult {
	var herr *cragkernel.HandoffError
	isHandoff := errors.As(err, &herr)
	if isHandoff {
		if stream && *wroteHeader {
			// 已开始输出报文后才出现的冲突极少见（续接校验在进程启动前完成）。
			writeCragStreamError(writer, herr.Code, herr.Message)
		} else {
			errType := slotErrTypeAPIError
			if herr.Status == http.StatusConflict || herr.Status == http.StatusGone {
				errType = "invalid_request_error"
			}
			writeAnthropicError(c, herr.Status, errType, herr.Code+": "+herr.Message)
		}
		s.slotKernel.RecordRequestOutcome("error")
		return &ForwardResult{Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}
	}
	if errors.Is(err, cragkernel.ErrTurnTimeout) {
		if stream && *wroteHeader {
			writeCragStreamError(writer, slotErrTypeAPIError, "slot_timeout")
		} else {
			writeAnthropicError(c, http.StatusGatewayTimeout, slotErrTypeAPIError, "slot_timeout")
		}
		s.slotKernel.RecordRequestOutcome("timeout")
		return &ForwardResult{Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}
	}
	var abortErr *cragkernel.UpstreamAbortError
	if errors.As(err, &abortErr) && abortErr.StatusCode >= 400 {
		// Aborted by an upstream error after the stream started (or without a
		// failover context): emit an SSE error frame rather than silently closing.
		errType, code := cragAbortStreamError(abortErr.StatusCode)
		if stream && *wroteHeader {
			writeCragStreamError(writer, errType, code)
		} else {
			status := abortErr.StatusCode
			if status < 400 || status >= 600 {
				status = http.StatusBadGateway
			}
			writeAnthropicError(c, status, errType, code)
		}
		s.slotKernel.RecordRequestOutcome("error")
		return &ForwardResult{Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}
	}
	if errors.Is(err, context.Canceled) {
		s.slotKernel.RecordRequestOutcome("canceled")
		return &ForwardResult{Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken, ClientDisconnect: true}
	}
	status, errType, code, retryAfter := slotErrorStatus(err)
	if retryAfter > 0 {
		c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))
	}
	if stream && *wroteHeader {
		writeCragStreamError(writer, errType, code)
	} else {
		writeAnthropicError(c, status, errType, code)
	}
	s.slotKernel.RecordRequestOutcome("error")
	return &ForwardResult{Model: model, Stream: stream, Duration: time.Since(start), FirstTokenMs: firstToken}
}

// cragAbortStreamError maps an upstream status that aborted an in-flight
// native turn onto the (error.type, code) pair of the in-stream SSE error frame.
func cragAbortStreamError(status int) (errType, code string) {
	switch status {
	case http.StatusTooManyRequests:
		return "rate_limit_error", "slot_upstream_rate_limited"
	case 529:
		return "overloaded_error", "slot_upstream_overloaded"
	case http.StatusServiceUnavailable:
		return "overloaded_error", "slot_upstream_unavailable"
	case http.StatusUnauthorized, http.StatusForbidden:
		return "authentication_error", "slot_upstream_auth_error"
	default:
		return "api_error", "slot_upstream_error"
	}
}

func writeCragStreamError(writer slotkernel.SSEWriter, errType, message string) {
	payload, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errType, "message": message},
	})
	_ = writer.WriteSSE("error", payload)
}

// cragApplyCanary applies the G11 CRAG persona canary. The decision uses the
// same TemplateCanary bucket/percent/tripped state as the mimic canary, so a
// billing alarm Trip() drops CRAG candidate traffic back to the stable operator
// settings too. The returned settings are a shallow copy with a cloned Crag
// block; the input settings (possibly shared runtime settings) are never
// mutated.
func (s *GatewayService) cragApplyCanary(accountID int64, settings *slotkernel.SlotKernelSettings) *slotkernel.SlotKernelSettings {
	if s == nil || s.slotKernel == nil || settings == nil {
		return settings
	}
	c := s.slotKernel.Canary()
	if c == nil {
		return settings
	}
	dec := c.DecideCrag(accountID)
	if !dec.UseCandidate || dec.Candidate == nil {
		return settings
	}
	cand := dec.Candidate
	out := *settings
	if settings.Crag != nil {
		cragCopy := *settings.Crag
		out.Crag = &cragCopy
	} else {
		out.Crag = &slotkernel.SlotCrag{}
	}
	if cand.PersonaPreset != "" {
		out.Crag.PersonaPreset = cand.PersonaPreset
	}
	if len(cand.CustomBlocks) > 0 {
		blocks := make([]slotkernel.SlotCragPromptBlock, 0, len(cand.CustomBlocks))
		for _, b := range cand.CustomBlocks {
			blocks = append(blocks, slotkernel.SlotCragPromptBlock{Text: b.Text})
		}
		out.Crag.CustomBlocks = blocks
	}
	if cand.CallerSystemPolicy != "" {
		out.Crag.CallerSystemPolicy = cand.CallerSystemPolicy
	}
	return &out
}

// canaryMimicPromptBlocks applies the P1-2 mimic-template canary: the
// deterministic accountID bucket decides between the candidate blocks and
// the stable blocks. Returns stable when no canary is active.
func (s *GatewayService) canaryMimicPromptBlocks(accountID int64, blocks string) string {
	if s == nil || s.slotKernel == nil {
		return blocks
	}
	c := s.slotKernel.Canary()
	if c == nil {
		return blocks
	}
	d := c.Decide(accountID)
	if d.UseCandidate && d.Blocks != "" {
		return d.Blocks
	}
	return blocks
}

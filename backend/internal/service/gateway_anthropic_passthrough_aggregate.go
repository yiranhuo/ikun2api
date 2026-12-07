package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
)

// 上游流式 / 下游同步。
//
// 背景：部分上游（例如经 Cloudflare 前置的线路）在非流式请求下要等整段生成结束
// 才吐首字节，一旦超过 CF 的 100s/125s 阈值就会被改写成 524，客户端只看到一个
// 超时错误（实测 latency_ms 125297）。改成「上游始终流式、下游按需同步」后，上游
// 很早就开始吐 SSE，连接持续有数据，不会撞上 CF 的空闲超时；下游客户端仍然按自己
// 的 stream 参数拿到对应形态。
//
// 聚合器刻意只做原始 JSON 级别的合并（不经过 apicompat.AnthropicResponse），因为
// 官方流式协议里除 message/content/usage 之外还会夹带 context_management 这类顶层
// 扩展字段，结构体白名单会把它们丢掉。原始 JSON 合并保证「上游发了就透出来」；
// 上游流式不回执时再由 echoAggregatedContextManagement 按请求补齐（见函数注释）。

type anthropicAggregateBlock struct {
	raw         json.RawMessage
	text        strings.Builder
	thinking    strings.Builder
	signature   strings.Builder
	partialJSON strings.Builder
	sawDelta    bool
}

// gatewayAnthropicAggregateResult 聚合产物。
type gatewayAnthropicAggregateResult struct {
	body []byte
	// passthroughJSON 表示上游其实回了一份完整 JSON（没有按流式返回），
	// 聚合器直接把原始 body 交给调用方，避免再解析一遍。
	passthroughJSON bool
}

// handleNonStreamingFromAnthropicPassthroughStream 强制上游以流式返回，读完整个
// SSE 后聚合为一份完整的 message JSON 再一次性写给客户端。
func (s *GatewayService) handleNonStreamingFromAnthropicPassthroughStream(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	account *Account,
	requestBody []byte,
	startTime time.Time,
	model string,
) (*ClaudeUsage, error) {
	if s.rateLimitService != nil {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}

	result, err := s.aggregateAnthropicPassthroughStream(ctx, resp, c, observer, account, requestBody, model)
	if err != nil {
		return nil, err
	}
	body := result.body

	observer.ObserveAnthropic(body)
	usage := parseClaudeUsageFromResponseBody(body)
	if IsForceCacheBilling(ctx) && usage.InputTokens > 0 {
		body, err = classifyAnthropicResponseInputAsCacheRead(body, usage)
		if err != nil {
			return nil, err
		}
	}

	writeAnthropicPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	// 上游此时是 text/event-stream，透传会把 SSE 头带给下游，导致 new-api 一类
	// 中间层把这份同步响应当成流来处理。这里强制改回 JSON（参照
	// gateway_forward_as_chat_completions.go 的同款处理）。
	header := c.Writer.Header()
	header.Del("Transfer-Encoding")
	header.Del("Content-Length")
	header.Del("Connection")
	header.Set("Content-Type", "application/json; charset=utf-8")

	body = restoreCompositeClientModel(ctx, body)
	body = reverseToolNamesIfPresent(c, body)
	// 主动换签（出方向）：聚合后的整块 JSON 一次改写，比逐事件改写简单可靠。
	body = s.rewriteResponseThinkingSignatures(ctx, body, thinkingSignatureClientModel(ctx, body, model))
	// 压缩仿真回执：把 compaction 块写回 content 首位并补 usage.iterations 记账。
	body = injectEmulatedClaudeCompaction(c, body, usage)
	// thinking-binding-controls 回执：聚合路径同样要带 input_transformations。
	body = injectClaudeThinkingDroppedTransform(c, body)
	body = injectEmulatedClaudePrewarm(c, body)
	c.Data(resp.StatusCode, "application/json; charset=utf-8", body)
	return usage, nil
}

func (s *GatewayService) aggregateAnthropicPassthroughStream(
	ctx context.Context,
	resp *http.Response,
	c *gin.Context,
	observer *upstreamResponseModelObserver,
	account *Account,
	requestBody []byte,
	model string,
) (*gatewayAnthropicAggregateResult, error) {
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}

	scanner := bufio.NewScanner(resp.Body)
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	type scanEvent struct {
		line string
		err  error
	}
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	go func() {
		// 扫描缓冲区只在这里归还：主循环可能提前返回，若两边都归还同一个
		// 指针，池里会出现重复条目，被别的连接复用后互相踩内存。
		defer putSSEScannerBuf64K(scanBuf)
		defer close(events)
		for scanner.Scan() {
			atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			select {
			case events <- scanEvent{line: scanner.Text()}:
			case <-done:
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case events <- scanEvent{err: err}:
			case <-done:
			}
		}
	}()
	defer close(done)

	top := map[string]json.RawMessage{}
	blocks := make([]*anthropicAggregateBlock, 0, 8)
	var usageRaw json.RawMessage
	var contextManagementRaw json.RawMessage
	var rawAll strings.Builder
	sawTerminal := false
	sawMessageStart := false

	applyEvent := func(lines []string) error {
		event := parseAnthropicSSEEvent(lines)
		if !event.hasData {
			return nil
		}
		data := strings.TrimSpace(event.data)
		if data == "" || data == "[DONE]" {
			return nil
		}
		observer.ObserveAnthropic([]byte(data))

		eventType := gjson.Get(data, "type").String()
		if eventType == "" {
			eventType = event.eventName
		}
		switch eventType {
		case "ping":
			return nil
		case "error":
			return fmt.Errorf("upstream stream error event: %s", truncateString(data, 300))
		case "message_start":
			msg := gjson.Get(data, "message")
			if !msg.Exists() || !msg.IsObject() {
				return fmt.Errorf("upstream message_start without message object")
			}
			if err := json.Unmarshal([]byte(msg.Raw), &top); err != nil {
				return fmt.Errorf("decode message_start: %w", err)
			}
			sawMessageStart = true
			if u := gjson.Get(data, "message.usage"); u.Exists() && u.IsObject() {
				usageRaw = json.RawMessage(append([]byte(nil), []byte(u.Raw)...))
			}
			if cm := gjson.Get(data, "message.context_management"); cm.Exists() {
				contextManagementRaw = json.RawMessage(append([]byte(nil), []byte(cm.Raw)...))
			}
			// message_start 里的 content 是空数组占位，真正内容靠 content_block_* 拼。
			delete(top, "content")
			delete(top, "usage")
			return nil
		case "content_block_start":
			cb := gjson.Get(data, "content_block")
			idx := int(gjson.Get(data, "index").Int())
			if !cb.Exists() || !cb.IsObject() || idx < 0 {
				return nil
			}
			for len(blocks) <= idx {
				blocks = append(blocks, nil)
			}
			blocks[idx] = &anthropicAggregateBlock{raw: json.RawMessage(append([]byte(nil), []byte(cb.Raw)...))}
			return nil
		case "content_block_delta":
			idx := int(gjson.Get(data, "index").Int())
			delta := gjson.Get(data, "delta")
			if idx < 0 || idx >= len(blocks) || blocks[idx] == nil || !delta.Exists() {
				return nil
			}
			block := blocks[idx]
			block.sawDelta = true
			switch delta.Get("type").String() {
			case "text_delta":
				block.text.WriteString(delta.Get("text").String())
			case "thinking_delta":
				block.thinking.WriteString(delta.Get("thinking").String())
			case "signature_delta":
				block.signature.WriteString(delta.Get("signature").String())
			case "input_json_delta":
				block.partialJSON.WriteString(delta.Get("partial_json").String())
			}
			return nil
		case "content_block_stop":
			return nil
		case "message_delta":
			if d := gjson.Get(data, "delta"); d.Exists() && d.IsObject() {
				for key, value := range d.Map() {
					switch key {
					case "type":
						// delta 自身的 type 不属于 message 顶层。
					default:
						// message_delta.delta 除了 stop_reason/stop_sequence，官方还会在
						// 这里下发扩展字段（如 safeguard_results、container、stop_details）。
						// 白名单枚举会把它们静默吃掉，客户端看到的是"字段消失"。
						// 聚合器的职责是"上游发了就透出来"，因此改为白名单外一律保留。
						top[key] = json.RawMessage(append([]byte(nil), []byte(value.Raw)...))
					}
				}
			}
			if u := gjson.Get(data, "usage"); u.Exists() && u.IsObject() {
				usageRaw = mergeUsageObject(usageRaw, []byte(u.Raw))
			}
			if cm := gjson.Get(data, "context_management"); cm.Exists() {
				contextManagementRaw = json.RawMessage(append([]byte(nil), []byte(cm.Raw)...))
			}
			return nil
		case "message_stop":
			sawTerminal = true
			return nil
		}
		return nil
	}

	pendingLines := make([]string, 0, 4)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				if len(pendingLines) > 0 {
					if err := applyEvent(pendingLines); err != nil {
						return nil, err
					}
					pendingLines = pendingLines[:0]
				}
				if !sawMessageStart {
					// 上游没按流式回：可能是忽略了 stream=true，也可能压根不支持。
					// 直接把收到的原始字节当完整 JSON 用，比报错更接近客户端预期。
					if fallback := jsonFallbackAggregate(rawAll.String()); len(fallback) > 0 {
						return &gatewayAnthropicAggregateResult{body: fallback, passthroughJSON: true}, nil
					}
					return nil, fmt.Errorf("upstream stream ended without message_start")
				}
				if !sawTerminal {
					return nil, fmt.Errorf("upstream stream ended without message_stop")
				}
				body, err := assembleAggregatedAnthropicMessage(top, blocks, usageRaw, contextManagementRaw)
				if err != nil {
					return nil, err
				}
				return &gatewayAnthropicAggregateResult{body: echoAggregatedContextManagement(requestBody, body)}, nil
			}
			if ev.err != nil {
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] aggregate SSE line too long: account=%d max_size=%d", account.ID, maxLineSize)
				}
				return nil, fmt.Errorf("aggregate stream read error: %w", ev.err)
			}
			if ev.line == "" {
				if len(pendingLines) == 0 {
					continue
				}
				if err := applyEvent(pendingLines); err != nil {
					return nil, err
				}
				pendingLines = pendingLines[:0]
				continue
			}
			if rawAll.Len() < 8*1024*1024 {
				rawAll.WriteString(ev.line)
				rawAll.WriteString("\n")
			}
			pendingLines = append(pendingLines, ev.line)
		case <-intervalCh:
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			logger.LegacyPrintf("service.gateway", "[Anthropic passthrough] aggregate stream idle timeout: account=%d model=%s interval=%s", account.ID, model, streamInterval)
			if s.rateLimitService != nil && ctx != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, model)
			}
			return nil, fmt.Errorf("aggregate stream idle timeout")
		}
	}
}

// jsonFallbackAggregate 在上游没有按流式返回时兜底：把攒到的字节当完整 JSON 用。
func jsonFallbackAggregate(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return nil
	}
	if !gjson.Get(trimmed, "content").Exists() {
		return nil
	}
	return []byte(trimmed)
}

func mergeRawJSONObject(base json.RawMessage, overlay []byte) json.RawMessage {
	merged := map[string]json.RawMessage{}
	if len(base) > 0 {
		_ = json.Unmarshal(base, &merged)
	}
	if len(overlay) > 0 {
		_ = json.Unmarshal(overlay, &merged)
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return base
	}
	return json.RawMessage(encoded)
}

// mergeUsageObject 合并流式 usage，且对 cache_creation 做一层深合并。
//
// 上游 message_start 的 usage 是完整形态：
//
//	"cache_creation": {"ephemeral_5m_input_tokens": 6583, "ephemeral_1h_input_tokens": 0}
//
// 但 message_delta 只携带「本次真正用过的那一侧」：
//
//	"cache_creation": {"ephemeral_5m_input_tokens": 6583}
//
// 如果按浅合并处理，delta 里的残缺对象整块覆盖掉 start 里的完整对象，
// 聚合出来的非流式响应就只剩一个键。客户端读
// usage.cache_creation.ephemeral_1h_input_tokens 拿到 undefined，
// 严格校验脚本据此判 FAIL（upstream-probe 的 usage 字段完整性用例）。
// 这里对 cache_creation 逐键合并，键以先出现者为准、缺失侧保留原值。
func mergeUsageObject(base json.RawMessage, overlay []byte) json.RawMessage {
	merged := mergeRawJSONObject(base, overlay)
	if len(merged) == 0 {
		return merged
	}
	baseCC := gjson.GetBytes(base, "cache_creation")
	overlayCC := gjson.GetBytes(overlay, "cache_creation")
	if !baseCC.IsObject() || !overlayCC.IsObject() {
		return merged
	}
	mergedCC := map[string]json.RawMessage{}
	for key, value := range baseCC.Map() {
		mergedCC[key] = json.RawMessage(append([]byte(nil), []byte(value.Raw)...))
	}
	for key, value := range overlayCC.Map() {
		mergedCC[key] = json.RawMessage(append([]byte(nil), []byte(value.Raw)...))
	}
	encodedCC, err := json.Marshal(mergedCC)
	if err != nil {
		return merged
	}
	out, err := sjson.SetRawBytes(merged, "cache_creation", encodedCC)
	if err != nil {
		return merged
	}
	return json.RawMessage(out)
}

func assembleAggregatedAnthropicMessage(
	top map[string]json.RawMessage,
	blocks []*anthropicAggregateBlock,
	usageRaw json.RawMessage,
	contextManagementRaw json.RawMessage,
) ([]byte, error) {
	content := make([]json.RawMessage, 0, len(blocks))
	for _, block := range blocks {
		if block == nil {
			continue
		}
		assembled, err := mergeAnthropicAggregateBlock(block)
		if err != nil {
			return nil, err
		}
		content = append(content, assembled)
	}
	if len(content) > 0 {
		encoded, err := json.Marshal(content)
		if err != nil {
			return nil, fmt.Errorf("encode aggregated content: %w", err)
		}
		top["content"] = json.RawMessage(encoded)
	} else if _, ok := top["content"]; !ok {
		top["content"] = json.RawMessage("[]")
	}
	if len(usageRaw) > 0 {
		top["usage"] = usageRaw
	}
	if len(contextManagementRaw) > 0 {
		top["context_management"] = contextManagementRaw
	}
	body, err := json.Marshal(top)
	if err != nil {
		return nil, fmt.Errorf("encode aggregated message: %w", err)
	}
	return body, nil
}

// mergeAnthropicAggregateBlock 把 content_block_start 的整块 JSON 与随后的 delta 合并。
// thinking 块的 signature 常常整段放在 signature_delta 里（start 时为空），必须覆盖写回。
func mergeAnthropicAggregateBlock(block *anthropicAggregateBlock) (json.RawMessage, error) {
	if !block.sawDelta {
		return block.raw, nil
	}
	merged := map[string]json.RawMessage{}
	if err := json.Unmarshal(block.raw, &merged); err != nil {
		return nil, fmt.Errorf("decode content block: %w", err)
	}
	blockType := ""
	if raw, ok := merged["type"]; ok {
		blockType = gjson.ParseBytes(raw).String()
	}
	switch blockType {
	case "text":
		merged["text"] = aggregateJSONString(block.text.String())
	case "thinking":
		merged["thinking"] = aggregateJSONString(block.thinking.String())
		if block.signature.Len() > 0 {
			merged["signature"] = aggregateJSONString(block.signature.String())
		}
	case "tool_use":
		joined := strings.TrimSpace(block.partialJSON.String())
		if joined != "" && json.Valid([]byte(joined)) {
			merged["input"] = json.RawMessage(joined)
		}
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode content block: %w", err)
	}
	return encoded, nil
}

// aggregateJSONString 把 Go string 序列化成 json.RawMessage 形态的 JSON string。
// 注意不要和 gateway_messages_cache.go 里的 mustJSONString 重名（同包会冲突）。
func aggregateJSONString(value string) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return encoded
}

// echoAggregatedContextManagement 在聚合结果缺少 context_management 回执时，
// 按原始请求里的 edits 补一份 applied_edits。
//
// 官方非流式响应会在顶层回 context_management.applied_edits，而流式协议没有对应
// 事件（149 侧 new-api 补丁也只往流里注 compaction 块，从未注入过 applied_edits，
// 见 relay-claude.go）。强制上游流式后如果没有这层补齐，同一份请求在
// stream=false 下会从「回执齐全」退化为「回执缺失」，客户端据此判断上下文清理
// 是否生效会误判。这里只补字段形状，不动 usage —— token 是否真降仍由上游决定。
func echoAggregatedContextManagement(requestBody []byte, body []byte) []byte {
	if len(body) == 0 || len(requestBody) == 0 {
		return body
	}
	if len(strings.TrimSpace(string(body))) <= 2 {
		return body
	}
	// 空 JSON 对象没有可回执的位置，原样返回（保持既有 no-op 语义）。
	if trimmed := strings.TrimSpace(string(body)); trimmed == "{}" {
		return body
	}
	// 上游回了非空的 applied_edits 就尊重它；回空数组 [] 说明上游没记账，
	// 这时要按请求补齐 —— 否则客户端看到空数组会认为清理没生效。
	if existing := gjson.GetBytes(body, "context_management.applied_edits"); existing.IsArray() && len(existing.Array()) > 0 {
		return body
	}
	edits := gjson.GetBytes(requestBody, "context_management.edits")
	if !edits.Exists() || !edits.IsArray() || len(edits.Array()) == 0 {
		return body
	}
	applied := make([]json.RawMessage, 0, len(edits.Array()))
	for _, edit := range edits.Array() {
		editType := edit.Get("type").String()
		if editType == "" {
			continue
		}
		entry := map[string]interface{}{"type": editType}
		if trigger := edit.Get("trigger"); trigger.Exists() && trigger.IsObject() {
			entry["trigger"] = json.RawMessage(trigger.Raw)
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		applied = append(applied, encoded)
	}
	if len(applied) == 0 {
		return body
	}
	encodedApplied, err := json.Marshal(applied)
	if err != nil {
		return body
	}
	updated, err := sjson.SetRawBytes(body, "context_management.applied_edits", encodedApplied)
	if err != nil {
		return body
	}
	return updated
}

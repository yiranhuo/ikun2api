package service

// 原生转发路径上的 thinking 签名换签。
//
// 为什么需要这个文件
// ================
// 签名引擎最初只挂在「Anthropic API Key 直通」那条路径上（gateway_anthropic_passthrough.go）。
// 那条路径只有在账号显式开启 extra.anthropic_passthrough 时才会走到，于是同一个分组里
// 没开 passthrough 的账号就完全不换签——同一个客户端 key 时而现签、时而拿到上游囤货。
//
// 这个文件把换签接到原生转发（handleStreamingResponse / handleNonStreamingResponse）上，
// 让「账号开不开 passthrough」不再影响换签是否生效。
//
// 流式路径的坑
// ===========
// gateway_upstream_response.go 的 processSSEEvent 有一条 fast path：sseEventNeedsJSONParse
// 对 content_block_delta / content_block_stop 返回 false，事件不解析 JSON 直接原样转发。
// 所以挂点必须在 fast path 之前，直接对 dataLine 字节做判断。
//
// 状态机复用 thinkingSignatureRewriteState.transformStreamEvent，本文件只负责把
// 「扣住 / 补发 / 改写」三态翻译成调用方能吃的返回值形状。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
)

// thinkingSignatureNativeRewriter 是原生转发路径上的流式换签适配器。
//
// 返回值约定：
//   - n == 0：整个事件不下发（对应上游的 signature_delta，真签名必须扣掉）
//   - n == 1：out[0] 就是该下发的那条 data 行（可能被改写，也可能是原文）
//   - n == 2：out[0] 是 content_block_stop 之前补发的 signature_delta，
//     out[1] 是原本要下发的 content_block_stop
type thinkingSignatureNativeRewriter struct {
	state *thinkingSignatureRewriteState
}

// newThinkingSignatureNativeRewriter 在换签未开启时返回 nil，调用方按 nil 跳过即可。
func (s *GatewayService) newThinkingSignatureNativeRewriter(ctx context.Context, model string) *thinkingSignatureNativeRewriter {
	state := s.newThinkingSignatureRewriteState(ctx, model)
	if state == nil {
		return nil
	}
	return &thinkingSignatureNativeRewriter{state: state}
}

var (
	sseDataEventTypeMarker       = []byte(`"type":"`)
	sseDataEventTypeMarkerSpaced = []byte(`"type": "`)
)

// rewriteInto 处理一条 SSE data 行（不含 "data:" 前缀）。
//
// 只在事件类型可能是 thinking 相关时才分配：其余事件原样返回，不复制字节。
func (r *thinkingSignatureNativeRewriter) rewriteInto(data []byte, out *[2][]byte) int {
	if r == nil || r.state == nil {
		out[0] = data
		return 1
	}

	switch sseEventTypeOf(data) {
	case "content_block_start", "content_block_delta", "content_block_stop":
		// 只有这三类事件能承载 thinking / signature，其余走零分配快路径。
	default:
		out[0] = data
		return 1
	}

	rewritten, drop := r.state.transformStreamEvent(string(data))
	if drop {
		return 0
	}

	// content_block_stop 之后状态机把待补发的假签名挂在 pendingSignature 上。
	// 顺序必须还原成官方形态：thinking_delta… → signature_delta → content_block_stop。
	if sig := r.state.pendingSignature; sig != "" {
		index := r.state.pendingIndex
		r.state.pendingSignature = ""
		out[0] = buildSignatureDeltaData(index, sig)
		out[1] = []byte(rewritten)
		return 2
	}

	if rewritten != string(data) {
		out[0] = []byte(rewritten)
		return 1
	}
	out[0] = data
	return 1
}

// flush 在流结束时补发还没出去的签名。
//
// 正常情况下 content_block_stop 一定会来，所以这里是防御性的：上游异常截断时
// 客户端已经收到了 thinking 正文却收不到签名，下一轮必然被自己拒掉。
func (r *thinkingSignatureNativeRewriter) flush() [][]byte {
	if r == nil || r.state == nil || r.state.pendingSignature == "" {
		return nil
	}
	sig := r.state.pendingSignature
	index := r.state.pendingIndex
	r.state.pendingSignature = ""
	return [][]byte{buildSignatureDeltaData(index, sig)}
}

// sseEventTypeOf 从 data 行里取顶层 type 字段，不解析整棵树也不分配字符串。
func sseEventTypeOf(data []byte) string {
	start := -1
	if idx := bytes.Index(data, sseDataEventTypeMarker); idx >= 0 {
		start = idx + len(sseDataEventTypeMarker)
	} else if idx := bytes.Index(data, sseDataEventTypeMarkerSpaced); idx >= 0 {
		start = idx + len(sseDataEventTypeMarkerSpaced)
	}
	if start < 0 || start >= len(data) {
		return ""
	}
	end := bytes.IndexByte(data[start:], '"')
	if end < 0 {
		return ""
	}
	// data 是 UTF-8 的 JSON，事件类型全是 ASCII，直接当字符串用不复制。
	b := data[start : start+end]
	return string(b)
}

// buildSignatureDeltaData 拼一条 signature_delta 的 data 行。
//
// 用 encoding/json 序列化而不是 fmt %q：签名是 base64，两种写法结果一样，
// 但 %q 会把非 ASCII 转义成 \uXXXX，长度就变了。这里统一走 json。
func buildSignatureDeltaData(index int64, signature string) []byte {
	payload, err := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": index,
		"delta": map[string]string{
			"type":      "signature_delta",
			"signature": signature,
		},
	})
	if err != nil {
		return []byte(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"signature_delta","signature":""}}`, index))
	}
	return payload
}

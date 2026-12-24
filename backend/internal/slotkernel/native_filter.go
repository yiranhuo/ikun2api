package slotkernel

import (
	"encoding/json"
)

// NativeToolStreamFilter rewrites stream-json events for crag native_tools_mode
// "merge_native": the inner CC runs its own builtin tools in-process and also
// bridges caller tools as SDK MCP tools. Only the bridged (caller) tool_use
// blocks may reach the caller; builtin tool_use blocks and their partial JSON
// deltas are dropped, and the surviving content blocks are re-indexed
// contiguously so downstream SSE assemblers see a well-formed message.
//
// The filter is stateful across one native turn: content_block_start assigns
// the outer index, content_block_delta/stop look it up. Events other than
// stream_event/assistant pass through untouched.
type NativeToolStreamFilter struct {
	allowed  map[string]bool
	remap    map[int]int
	dropped  map[int]bool
	next     int
	sawStart bool
}

// NewNativeToolStreamFilter keeps tool_use blocks whose name is in the allowed
// list (the bridged caller tools).
func NewNativeToolStreamFilter(allowedNames []string) *NativeToolStreamFilter {
	allowed := make(map[string]bool, len(allowedNames))
	for _, n := range allowedNames {
		allowed[n] = true
	}
	return &NativeToolStreamFilter{
		allowed: allowed,
		remap:   map[int]int{},
		dropped: map[int]bool{},
	}
}

// Filter returns the event to emit (keep=false means drop it). A non-nil error
// means the event could not be decoded and must be dropped silently (matching
// Bridge, which ignores malformed events).
func (f *NativeToolStreamFilter) Filter(ev StreamEvent) (StreamEvent, bool, error) {
	if f == nil || len(ev.Raw) == 0 {
		return ev, true, nil
	}
	switch ev.Type {
	case "stream_event":
		return f.filterStreamEvent(ev)
	case "assistant":
		return f.filterAssistant(ev)
	}
	return ev, true, nil
}

func (f *NativeToolStreamFilter) filterStreamEvent(ev StreamEvent) (StreamEvent, bool, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(ev.Raw, &env); err != nil {
		return ev, false, nil
	}
	rawEvent, ok := env["event"]
	if !ok || len(rawEvent) == 0 || string(rawEvent) == "null" {
		return ev, true, nil
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(rawEvent, &inner); err != nil {
		return ev, false, nil
	}
	var typ string
	_ = json.Unmarshal(inner["type"], &typ)
	switch typ {
	case "content_block_start":
		return f.filterBlockStart(ev, env, inner)
	case "content_block_delta", "content_block_stop":
		idx, has := jsonIndex(inner["index"])
		if !has {
			return ev, true, nil
		}
		if f.dropped[idx] {
			return ev, false, nil
		}
		if newIdx, ok := f.remap[idx]; ok && newIdx != idx {
			raw, _ := json.Marshal(newIdx)
			inner["index"] = raw
			return rebuildStreamEvent(ev, env, inner)
		}
		return ev, true, nil
	}
	return ev, true, nil
}

func (f *NativeToolStreamFilter) filterBlockStart(ev StreamEvent, env, inner map[string]json.RawMessage) (StreamEvent, bool, error) {
	idx, has := jsonIndex(inner["index"])
	if !has {
		return ev, true, nil
	}
	f.sawStart = true
	var cb struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(inner["content_block"], &cb)
	if cb.Type == "tool_use" && !f.allowed[cb.Name] {
		f.dropped[idx] = true
		return ev, false, nil
	}
	newIdx := f.next
	f.next++
	f.remap[idx] = newIdx
	if newIdx != idx {
		raw, _ := json.Marshal(newIdx)
		inner["index"] = raw
		return rebuildStreamEvent(ev, env, inner)
	}
	return ev, true, nil
}

func (f *NativeToolStreamFilter) filterAssistant(ev StreamEvent) (StreamEvent, bool, error) {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(ev.Raw, &outer); err != nil {
		return ev, false, nil
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(outer["message"], &msg); err != nil {
		return ev, true, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(msg["content"], &blocks); err != nil {
		return ev, true, nil
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	for _, b := range blocks {
		var cb struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(b, &cb) == nil && cb.Type == "tool_use" && !f.allowed[cb.Name] {
			continue
		}
		kept = append(kept, b)
	}
	if len(kept) == len(blocks) {
		return ev, true, nil
	}
	rawContent, _ := json.Marshal(kept)
	msg["content"] = rawContent
	rawMsg, _ := json.Marshal(msg)
	outer["message"] = rawMsg
	rawOuter, _ := json.Marshal(outer)
	out := ev
	out.Raw = rawOuter
	return out, true, nil
}

func jsonIndex(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

func rebuildStreamEvent(ev StreamEvent, env, inner map[string]json.RawMessage) (StreamEvent, bool, error) {
	rawInner, err := json.Marshal(inner)
	if err != nil {
		return ev, false, nil
	}
	env["event"] = rawInner
	rawEnv, err := json.Marshal(env)
	if err != nil {
		return ev, false, nil
	}
	out := ev
	out.Raw = rawEnv
	return out, true, nil
}

// FilterBridgeStateForTools returns a copy of state whose ToolUses contain only
// tool_use blocks whose name is in allowed. Used for merge_native non-streaming
// responses and emitted state so builtin tool calls never leak to the caller.
func FilterBridgeStateForTools(state *BridgeState, allowedNames []string) *BridgeState {
	if state == nil {
		return nil
	}
	allowed := make(map[string]bool, len(allowedNames))
	for _, n := range allowedNames {
		allowed[n] = true
	}
	cp := &BridgeState{
		SessionID:                  state.SessionID,
		SawStreamEvent:             state.SawStreamEvent,
		SawMessageStop:             state.SawMessageStop,
		Started:                    state.Started,
		Model:                      state.Model,
		InputTokens:                state.InputTokens,
		OutputTokens:               state.OutputTokens,
		CacheCreationInputTokens:   state.CacheCreationInputTokens,
		CacheReadInputTokens:       state.CacheReadInputTokens,
		CacheCreation5mTokens:      state.CacheCreation5mTokens,
		CacheCreation1hTokens:      state.CacheCreation1hTokens,
		StopReason:                 state.StopReason,
		IsError:                    state.IsError,
		ErrorSubtype:               state.ErrorSubtype,
		ErrorMessage:               state.ErrorMessage,
		ResultText:                 state.ResultText,
		Usage:                      state.Usage,
		apiErrorStatus:             append(json.RawMessage(nil), state.apiErrorStatus...),
	}
	cp.Text.WriteString(state.Text.String())
	cp.BridgeAggregate.Text.WriteString(state.BridgeAggregate.Text.String())
	for _, u := range state.BridgeAggregate.ToolUses {
		if allowed[u.Name] {
			cp.BridgeAggregate.ToolUses = append(cp.BridgeAggregate.ToolUses, u)
		}
	}
	return cp
}

// HasTool reports whether name is one of the bridged caller tool names.
func (f *NativeToolStreamFilter) HasTool(name string) bool {
	if f == nil {
		return false
	}
	return f.allowed[name]
}

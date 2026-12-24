package slotkernel

import (
	"encoding/json"
	"testing"
)

func TestNativeToolStreamFilter_DropsBuiltinBlocksAndReindexes(t *testing.T) {
	f := NewNativeToolStreamFilter([]string{"t1"})

	mk := func(raw string) StreamEvent {
		return StreamEvent{Type: "stream_event", Raw: json.RawMessage(raw)}
	}
	// block 0: text → kept at index 0
	out, keep, _ := f.Filter(mk(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`))
	if !keep {
		t.Fatal("text block must be kept")
	}
	var env struct {
		Event struct {
			Index int `json:"index"`
		} `json:"event"`
	}
	_ = json.Unmarshal(out.Raw, &env)
	if env.Event.Index != 0 {
		t.Fatalf("text index = %d", env.Event.Index)
	}
	// block 1: builtin Bash tool_use → dropped, delta/stop dropped
	_, keep, _ = f.Filter(mk(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"b1","name":"Bash","input":{}}}}`))
	if keep {
		t.Fatal("builtin tool_use start must be dropped")
	}
	_, keep, _ = f.Filter(mk(`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"x\"}"}}}`))
	if keep {
		t.Fatal("builtin delta must be dropped")
	}
	_, keep, _ = f.Filter(mk(`{"type":"stream_event","event":{"type":"content_block_stop","index":1}}`))
	if keep {
		t.Fatal("builtin stop must be dropped")
	}
	// block 2 (source) caller tool_use t1 → re-indexed to 1
	out, keep, _ = f.Filter(mk(`{"type":"stream_event","event":{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"c1","name":"t1","input":{}}}}`))
	if !keep {
		t.Fatal("caller tool_use must be kept")
	}
	_ = json.Unmarshal(out.Raw, &env)
	if env.Event.Index != 1 {
		t.Fatalf("caller index = %d, want 1", env.Event.Index)
	}
	// its delta follows the remap
	out, keep, _ = f.Filter(mk(`{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}}`))
	if !keep {
		t.Fatal("caller delta must be kept")
	}
	_ = json.Unmarshal(out.Raw, &env)
	if env.Event.Index != 1 {
		t.Fatalf("caller delta index = %d, want 1", env.Event.Index)
	}
	// assistant event: content filtered to caller block only
	out, keep, _ = f.Filter(StreamEvent{Type: "assistant", Raw: json.RawMessage(`{"type":"assistant","message":{"content":[{"type":"text","text":"hi"},{"type":"tool_use","id":"b1","name":"Bash","input":{}},{"type":"tool_use","id":"c1","name":"t1","input":{"x":1}}]}}`)})
	if !keep {
		t.Fatal("assistant event kept")
	}
	var as struct {
		Message struct {
			Content []struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(out.Raw, &as); err != nil {
		t.Fatal(err)
	}
	if len(as.Message.Content) != 2 || as.Message.Content[0].Type != "text" || as.Message.Content[1].ID != "c1" {
		t.Fatalf("filtered assistant content = %+v", as.Message.Content)
	}
	// non-stream/result events pass through untouched
	ev := StreamEvent{Type: "result", Raw: json.RawMessage(`{"type":"result","is_error":false}`)}
	if o, k, _ := f.Filter(ev); !k || string(o.Raw) != string(ev.Raw) {
		t.Fatal("result event must pass through")
	}
	st := &BridgeState{Model: "m", BridgeAggregate: BridgeAggregate{ToolUses: []BridgeToolUse{{ID: "b1", Name: "Bash"}, {ID: "c1", Name: "t1"}}}}
	cp := FilterBridgeStateForTools(st, []string{"t1"})
	if len(cp.BridgeAggregate.ToolUses) != 1 || cp.BridgeAggregate.ToolUses[0].ID != "c1" {
		t.Fatalf("filtered state tool uses = %+v", cp.BridgeAggregate.ToolUses)
	}
	if len(st.BridgeAggregate.ToolUses) != 2 {
		t.Fatal("original state must not be mutated")
	}
}

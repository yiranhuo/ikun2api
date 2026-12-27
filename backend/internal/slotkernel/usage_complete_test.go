package slotkernel

import (
	"testing"
)

func TestBridgeUsageCompleteness(t *testing.T) {
	// 1. true zeros reported by the provider → complete, nothing missing.
	st := &BridgeState{}
	st.AggregateCollect(StreamEvent{Type: "result", Subtype: "success", Raw: []byte(`{"type":"result","subtype":"success","usage":{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0}}`)})
	if !st.UsageComplete() {
		t.Fatal("reported zeros must be usage_complete")
	}
	if missing := st.UsageMissingFields(); len(missing) != 0 {
		t.Fatalf("missing = %v, want none", missing)
	}
	if !st.UsageFieldPresent("input_tokens") || !st.UsageFieldPresent("output_tokens") || !st.UsageFieldPresent("cache_read_input_tokens") {
		t.Fatal("reported fields must be present")
	}
	if st.UsageFieldPresent("cache_creation_input_tokens") {
		t.Fatal("unreported cache_creation_input_tokens must stay absent")
	}
	if st.InputTokens != 0 || st.OutputTokens != 0 {
		t.Fatalf("values changed: in=%d out=%d", st.InputTokens, st.OutputTokens)
	}

	// 2. result without a usage object → incomplete, required fields missing.
	st2 := &BridgeState{}
	st2.AggregateCollect(StreamEvent{Type: "result", Subtype: "success", Raw: []byte(`{"type":"result","subtype":"success"}`)})
	if st2.UsageComplete() {
		t.Fatal("result without usage must not be usage_complete")
	}
	missing := st2.UsageMissingFields()
	if len(missing) != 2 || missing[0] != "input_tokens" || missing[1] != "output_tokens" {
		t.Fatalf("missing = %v", missing)
	}

	// 3. partial usage: only output_tokens reported → complete (result carried
	// usage) but input_tokens flagged missing rather than assumed 0.
	st3 := &BridgeState{}
	st3.AggregateCollect(StreamEvent{Type: "result", Subtype: "success", Raw: []byte(`{"type":"result","subtype":"success","usage":{"output_tokens":7}}`)})
	if !st3.UsageComplete() {
		t.Fatal("result with partial usage object must be usage_complete")
	}
	missing = st3.UsageMissingFields()
	if len(missing) != 1 || missing[0] != "input_tokens" {
		t.Fatalf("missing = %v", missing)
	}
	if !st3.UsageFieldPresent("output_tokens") || st3.OutputTokens != 7 {
		t.Fatalf("output_tokens = %d present=%v", st3.OutputTokens, st3.UsageFieldPresent("output_tokens"))
	}

	// 4. usage reported only via streamed message_start/message_delta but the
	// terminal result has no usage → not complete.
	st4 := &BridgeState{}
	if err := Bridge(StreamEvent{Type: "stream_event", Raw: []byte(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"x","content":[],"usage":{"input_tokens":11,"output_tokens":1}}}}`)}, SSEWriterFunc(func(string, []byte) error { return nil }), st4); err != nil {
		t.Fatalf("message_start: %v", err)
	}
	if st4.InputTokens != 11 {
		t.Fatalf("input_tokens = %d", st4.InputTokens)
	}
	st4.AggregateCollect(StreamEvent{Type: "result", Subtype: "success", Raw: []byte(`{"type":"result","subtype":"success"}`)})
	if st4.UsageComplete() {
		t.Fatal("streamed usage without result.usage must not be usage_complete")
	}

	// 5. nil state is safe.
	var nilState *BridgeState
	if nilState.UsageComplete() || nilState.UsageFieldPresent("input_tokens") || nilState.UsageMissingFields() != nil {
		t.Fatal("nil state must report zero values")
	}
}

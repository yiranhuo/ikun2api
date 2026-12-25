package cragkernel

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

func seedTestHistory() []slotkernel.SlotMessage {
	return []slotkernel.SlotMessage{
		{Role: "user", Content: json.RawMessage(`"My name is Bob. Remember it."`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"Hi Bob, noted."}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"What is my name?"}]`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"text","text":"Bob."},{"type":"tool_use","id":"toolu_1","name":"t1","input":{"x":1}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"42","is_error":false}]`)},
	}
}

func TestBuildCallerHistorySeedRows_ChainBlocksAndSnapshot(t *testing.T) {
	blocks := []string{"You are Claude Code, Anthropic's official CLI for Claude.", "PROBE_SYS"}
	var tools []slotkernel.MCPTool
	tools = append(tools, slotkernel.MCPTool{Name: "t1", Description: "probe", InputSchema: json.RawMessage(`{"type":"object"}`)})
	rows := buildCallerHistorySeedRows(seedTestHistory(), "native-1", "/home/user/work", "2.1.353", "claude-opus-4-5", blocks, tools)
	if len(rows) < 6 {
		t.Fatalf("rows = %d, want >= 6", len(rows))
	}
	var prev string
	seenSnapshot := false
	var texts []string
	var toolUseID string
	for i, r := range rows {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(r, &m); err != nil {
			t.Fatalf("row %d invalid json: %v", i, err)
		}
		var typ string
		_ = json.Unmarshal(m["type"], &typ)
		var parent *string
		_ = json.Unmarshal(m["parentUuid"], &parent)
		if i == 0 && parent != nil {
			t.Fatalf("first row parentUuid = %v, want null", *parent)
		}
		if i > 0 {
			if parent == nil || *parent != prev {
				t.Fatalf("row %d parentUuid = %v, want %s", i, parent, prev)
			}
		}
		var u string
		_ = json.Unmarshal(m["uuid"], &u)
		prev = u
		var sid string
		_ = json.Unmarshal(m["sessionId"], &sid)
		if sid != "native-1" {
			t.Fatalf("row %d sessionId = %q", i, sid)
		}
		if typ == "attachment" {
			var att map[string]json.RawMessage
			_ = json.Unmarshal(m["attachment"], &att)
			if string(att["type"]) == `"prompt_snapshot"` {
				seenSnapshot = true
				var sp []string
				_ = json.Unmarshal(att["systemPrompt"], &sp)
				if len(sp) != 2 || sp[0] != blocks[0] {
					t.Fatalf("systemPrompt = %v", sp)
				}
				if !strings.Contains(string(att["tools"]), `"name":"t1"`) {
					t.Fatalf("tools missing: %s", att["tools"])
				}
			}
			continue
		}
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(m["message"], &msg); err != nil {
			t.Fatalf("row %d message: %v", i, err)
		}
		var cbList []json.RawMessage
		if err := json.Unmarshal(msg.Content, &cbList); err != nil {
			// A plain string user prompt row.
			var oneText string
			if serr := json.Unmarshal(msg.Content, &oneText); serr != nil {
				t.Fatalf("row %d content: %v", i, err)
			}
			texts = append(texts, oneText)
			continue
		}
		for _, cb := range cbList {
			var b struct {
				Type      string `json:"type"`
				Text      string `json:"text"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			}
			_ = json.Unmarshal(cb, &b)
			switch b.Type {
			case "text":
				texts = append(texts, b.Text)
			case "tool_use":
				toolUseID = b.ID
			case "tool_result":
				if toolUseID == "" || b.ToolUseID != toolUseID {
					t.Fatalf("tool_result %q does not pair with tool_use %q", b.ToolUseID, toolUseID)
				}
			}
		}
	}
	if !seenSnapshot {
		t.Fatal("no prompt_snapshot attachment emitted")
	}
	joined := strings.Join(texts, "|")
	for _, want := range []string{"My name is Bob. Remember it.", "Hi Bob, noted.", "What is my name?", "Bob."} {
		if !strings.Contains(joined, want) {
			t.Fatalf("seed text %q missing from %q", want, joined)
		}
	}
}

func TestSnapshotMatchesHistory(t *testing.T) {
	turn := &slotkernel.SlotTurn{
		History: []slotkernel.SlotMessage{
			{Role: "user", Content: json.RawMessage(`"My name is Bob."`)},
			{Role: "assistant", Content: json.RawMessage(`"Hi Bob."`)},
			{Role: "user", Content: json.RawMessage(`"What is my name?"`)},
			{Role: "assistant", Content: json.RawMessage(`"Bob."`)},
		},
		Text:    "Where do I live?",
		HasText: true,
	}
	rows := buildCallerHistorySeedRows(turn.History, "n", "/w", "2.1.353", "m", []string{"sys"}, nil)
	if !snapshotMatchesHistory(rows, turn) {
		t.Fatal("seed built from the same history must match")
	}
	// CLI rows appended (assistant answer + synthetic continue rows) stay matching.
	rows = append(rows, []byte(`{"type":"assistant","madeBy":"model","message":{"role":"assistant","content":[{"type":"text","text":"Bob."}]}}`))
	rows = append(rows, []byte(`{"type":"user","message":{"role":"user","content":"continue"}}`))
	rows = append(rows, []byte(`{"type":"assistant","madeBy":"other","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"No response requested."}]}}`))
	if !snapshotMatchesHistory(rows, turn) {
		t.Fatal("appended answers/CLI artifacts must keep matching")
	}
	// The old snapshot lacks the caller's real text → mismatch → rebuilt.
	old := [][]byte{[]byte(`{"type":"user","message":{"role":"user","content":"something else"}}`)}
	if snapshotMatchesHistory(old, turn) {
		t.Fatal("edited prefix must not match")
	}
	// Caller edited its history (compacted) → mismatch.
	turn2 := &slotkernel.SlotTurn{
		History: []slotkernel.SlotMessage{{Role: "user", Content: json.RawMessage(`"Summary: user is Bob."`)}},
		Text:    "Where do I live?", HasText: true,
	}
	if snapshotMatchesHistory(rows, turn2) {
		t.Fatal("compacted caller history must not match the old snapshot")
	}
	// No history → legacy resume stays allowed.
	if !snapshotMatchesHistory(old, &slotkernel.SlotTurn{Text: "hi", HasText: true}) {
		t.Fatal("no-history turn must keep legacy resume")
	}
}

func TestStripForeignThinkingSeed(t *testing.T) {
	rows := [][]byte{
		[]byte(`{"type":"user","message":{"role":"user","content":"hi"}}`),
		[]byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"secret","signature":"sig"},{"type":"redacted_thinking","data":"xx"},{"type":"text","text":"hello"}]}}`),
		[]byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"only","signature":"s"}]}}`),
		[]byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"t1","input":{}}]}}`),
	}
	out := stripForeignThinkingSeed(rows)
	if len(out) != 3 {
		t.Fatalf("len = %d, want 3 (thinking-only row dropped)", len(out))
	}
	all := strings.Join([]string{string(out[0]), string(out[1]), string(out[2])}, "\n")
	if strings.Contains(all, "thinking") || strings.Contains(all, "redacted_thinking") || strings.Contains(all, `"sig"`) {
		t.Fatalf("foreign thinking survives: %s", all)
	}
	if !strings.Contains(all, `"text":"hello"`) || !strings.Contains(all, `"tool_use"`) {
		t.Fatalf("visible blocks lost: %s", all)
	}
}

func TestSnapshotAccountIDPersists(t *testing.T) {
	dir := t.TempDir()
	k := &Kernel{sessions: map[string]*sessionSnapshot{}}
	k.sessionsPath = dir + "/sessions.json"
	k.putSnapshot(KeyTenant(1), "s", &sessionSnapshot{NativeSessionID: "n1", Rows: [][]byte{[]byte(`{"type":"user"}`)}, AccountID: 7})
	k2 := &Kernel{sessions: map[string]*sessionSnapshot{}}
	k2.sessionsPath = k.sessionsPath
	if err := k2.loadSessions(); err != nil {
		t.Fatal(err)
	}
	got := k2.getSnapshot(KeyTenant(1), "s")
	if got == nil || got.AccountID != 7 {
		t.Fatalf("account id lost: %+v", got)
	}
}

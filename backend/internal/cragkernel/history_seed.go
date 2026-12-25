package cragkernel

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/google/uuid"
)

// ---- G1: cold-start history import ----
//
// The native CLI accepts a synthetic transcript on --resume even when none of
// the rows were written by a previous CLI process (measured with CC 2.1.353:
// seeded user/assistant text rows + a prompt_snapshot attachment are forwarded
// upstream as the conversation history). When the gateway has no stored
// snapshot/handoff for the caller session (restart, LRU eviction, new session
// key, first time the caller sends its history) the kernel now seeds the
// transcript from the caller's own messages[] instead of sending only the last
// user text. The caller's history is always the source of truth: if a stored
// snapshot no longer matches the caller's history (edited/compacted prefix) it
// is discarded and rebuilt the same way.

// contentTextParts returns the joined text blocks of an Anthropic message
// content (string or block array) and whether the message carries tool_result.
func contentTextParts(content json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s), false
		}
		return "", false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return "", false
	}
	var parts []string
	hasToolResult := false
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				parts = append(parts, t)
			}
		case "tool_result":
			hasToolResult = true
		}
	}
	return strings.Join(parts, "\n"), hasToolResult
}

// isCLIArtifactText reports CLI-injected texts that never come from the caller:
// system-reminder frames and the synthetic "continue" user frame.
func isCLIArtifactText(s string) bool {
	return s == "continue" || strings.HasPrefix(s, "<system-reminder>")
}

// stripReminderSuffix cuts a trailing CLI-appended system-reminder paragraph
// ("\n\n<system-reminder>...") from an assistant text stored in a snapshot.
func stripReminderSuffix(s string) string {
	if i := strings.Index(s, "\n\n<system-reminder>"); i >= 0 {
		return s[:i]
	}
	return s
}

// callerVisibleText extracts what the caller actually typed: text blocks that
// are not CLI system-reminder frames, with any trailing reminder paragraph
// removed. Used to compare stored snapshots with the caller's history.
func callerVisibleText(content json.RawMessage) string {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(stripReminderSuffix(s))
		}
		return ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type != "text" {
			continue
		}
		t := stripReminderSuffix(strings.TrimSpace(b.Text))
		if t == "" || isCLIArtifactText(t) {
			continue
		}
		parts = append(parts, t)
	}
	return strings.Join(parts, "\n")
}

// callerHistoryTextSequence returns the caller-visible text sequence of the
// prior history messages (the trigger message is not part of the stored
// snapshot yet and is excluded).
func callerHistoryTextSequence(turn *slotkernel.SlotTurn) []string {
	if turn == nil {
		return nil
	}
	var out []string
	for _, m := range turn.History {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		txt := callerVisibleText(m.Content)
		if txt == "" || isCLIArtifactText(txt) {
			continue
		}
		out = append(out, txt)
	}
	return out
}

// snapshotTextSequence extracts the same caller-visible sequence from stored
// transcript rows, skipping CLI artifacts (system-reminder user frames,
// "continue" frames, synthetic "No response requested." rows, tool_result rows).
func snapshotTextSequence(rows [][]byte) []string {
	var out []string
	for _, r := range rows {
		var m struct {
			Type    string `json:"type"`
			MadeBy  string `json:"madeBy"`
			Message struct {
				Content json.RawMessage `json:"content"`
				Model   string          `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal(r, &m) != nil {
			continue
		}
		if m.Type != "user" && m.Type != "assistant" {
			continue
		}
		if m.Type == "assistant" && (m.MadeBy == "other" || m.Message.Model == "<synthetic>") {
			continue
		}
		_, hasTR := contentTextParts(m.Message.Content)
		if hasTR {
			continue
		}
		txt := callerVisibleText(m.Message.Content)
		if txt == "" || isCLIArtifactText(txt) {
			continue
		}
		out = append(out, txt)
	}
	return out
}

// snapshotMatchesHistory reports whether the stored snapshot still reflects the
// caller's history (append-only). When the caller edits/compacts earlier
// messages the shared prefix diverges and the snapshot must be rebuilt from the
// caller history. A snapshot with no extractable text cannot be compared and is
// treated as matching (keeps legacy resume behaviour).
func snapshotMatchesHistory(rows [][]byte, turn *slotkernel.SlotTurn) bool {
	if turn == nil || len(turn.History) == 0 {
		return true
	}
	want := callerHistoryTextSequence(turn)
	if len(want) == 0 {
		return true
	}
	got := snapshotTextSequence(rows)
	// The stored snapshot is the prior history plus the previous trigger and
	// answer, so it must start with exactly the caller's current history.
	if len(got) < len(want) {
		return false
	}
	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

// seedContentBlock is the normalized subset of Anthropic content blocks kept
// when seeding a transcript: text, tool_use (assistant) and tool_result (user).
// Unknown/thinking/image blocks are dropped (they were never forwarded by the
// native text-only bridge before G1 either).
type seedContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

func normalizeSeedToolResultContent(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`""`)
	}
	if trimmed[0] == '"' {
		return append(json.RawMessage(nil), trimmed...)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" {
				parts = append(parts, b.Text)
			}
		}
		out, _ := json.Marshal(strings.Join(parts, "\n"))
		return out
	}
	return append(json.RawMessage(nil), trimmed...)
}

// buildCallerHistorySeedRows converts the caller's prior messages into CC
// transcript rows (user prompt rows, assistant rows with text/tool_use,
// user tool_result rows) chained by parentUuid, plus one prompt_snapshot
// attachment carrying the synthesized system prompt and bridged tools.
func buildCallerHistorySeedRows(history []slotkernel.SlotMessage, nativeID, cwdDir, version, model string, blocks []string, tools []slotkernel.MCPTool) [][]byte {
	var rows [][]byte
	base := time.Now().UTC().Add(-time.Second)
	seq := 0
	nextTS := func() string {
		seq++
		return base.Add(time.Duration(seq) * time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	}
	promptID := func() string { return uuid.NewString() }
	prev := ""
	var prevAssistantToolUUID string
	promptIndex := 0
	appendRow := func(v any) {
		if raw, err := json.Marshal(v); err == nil {
			rows = append(rows, raw)
		}
	}
	emitUserText := func(text string) {
		u := uuid.NewString()
		appendRow(map[string]any{
			"parentUuid":     nullableUUID(prev),
			"isSidechain":    false,
			"promptId":       promptID(),
			"type":           "user",
			"message":        map[string]any{"role": "user", "content": text},
			"uuid":           u,
			"timestamp":      nextTS(),
			"permissionMode": "bypassPermissions",
			"promptSource":   "sdk",
			"sentAtMs":       time.Now().UnixMilli(),
			"rowSource":      "local",
			"turnOrigin":     "sdk",
			"turnPromptId":   promptID(),
			"turnPosition":   map[string]any{"promptIndex": promptIndex, "turnIndex": promptIndex + 1},
			"userType":       "external",
			"entrypoint":     "sdk-cli",
			"cwd":            cwdDir,
			"sessionId":      nativeID,
			"version":        version,
			"gitBranch":      "HEAD",
		})
		prev = u
		promptIndex++
	}
	emitSnapshotAttachment := func() {
		u := uuid.NewString()
		appendRow(map[string]any{
			"attachment": map[string]any{
				"type":               "prompt_snapshot",
				"contextRendering":   "announced",
				"echoWireToolInputs": false,
				"reminderFold":       false,
				"systemPrompt":       blocks,
				"tools":              snapshotTools(tools),
			},
			"cwd":         cwdDir,
			"entrypoint":  "sdk-cli",
			"gitBranch":   "HEAD",
			"isSidechain": false,
			"parentUuid":  nullableUUID(prev),
			"sessionId":   nativeID,
			"timestamp":   nextTS(),
			"type":        "attachment",
			"userType":    "external",
			"uuid":        u,
			"version":     version,
		})
		prev = u
	}
	snapshotEmitted := false
	for _, m := range history {
		switch m.Role {
		case "user":
			trimmed := bytes.TrimSpace(m.Content)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			if trimmed[0] == '"' {
				var s string
				if json.Unmarshal(trimmed, &s) != nil || strings.TrimSpace(s) == "" {
					continue
				}
				emitUserText(s)
				if !snapshotEmitted {
					emitSnapshotAttachment()
					snapshotEmitted = true
				}
				continue
			}
			var blocksIn []json.RawMessage
			if json.Unmarshal(trimmed, &blocksIn) != nil {
				continue
			}
			var texts []string
			var trBlocks []seedContentBlock
			for _, raw := range blocksIn {
				var b struct {
					Type      string          `json:"type"`
					Text      string          `json:"text"`
					ToolUseID string          `json:"tool_use_id"`
					Content   json.RawMessage `json:"content"`
					IsError   bool            `json:"is_error"`
				}
				if json.Unmarshal(raw, &b) != nil {
					continue
				}
				switch b.Type {
				case "text":
					if strings.TrimSpace(b.Text) != "" {
						texts = append(texts, b.Text)
					}
				case "tool_result":
					trBlocks = append(trBlocks, seedContentBlock{
						Type:      "tool_result",
						ToolUseID: b.ToolUseID,
						Content:   normalizeSeedToolResultContent(b.Content),
						IsError:   b.IsError,
					})
				}
			}
			if len(trBlocks) > 0 {
				u := uuid.NewString()
				content := make([]seedContentBlock, 0, len(trBlocks))
				content = append(content, trBlocks...)
				parent := prevAssistantToolUUID
				if parent == "" {
					parent = prev
				}
				row := map[string]any{
					"cwd":         cwdDir,
					"entrypoint":  "sdk-cli",
					"gitBranch":   "HEAD",
					"isSidechain": false,
					"message":     map[string]any{"content": content, "role": "user"},
					"parentUuid":  nullableUUID(parent),
					"sessionId":   nativeID,
					"timestamp":   nextTS(),
					"type":        "user",
					"userType":    "external",
					"uuid":        u,
					"version":     version,
				}
				if parent != "" {
					row["sourceToolAssistantUUID"] = parent
				}
				appendRow(row)
				prev = u
				continue
			}
			if len(texts) > 0 {
				emitUserText(strings.Join(texts, "\n"))
				if !snapshotEmitted {
					emitSnapshotAttachment()
					snapshotEmitted = true
				}
			}
		case "assistant":
			trimmed := bytes.TrimSpace(m.Content)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var out []seedContentBlock
			stopReason := "end_turn"
			if trimmed[0] == '"' {
				var s string
				if json.Unmarshal(trimmed, &s) != nil || strings.TrimSpace(s) == "" {
					continue
				}
				out = append(out, seedContentBlock{Type: "text", Text: s})
			} else {
				var blocksIn []json.RawMessage
				if json.Unmarshal(trimmed, &blocksIn) != nil {
					continue
				}
				for _, raw := range blocksIn {
					var b struct {
						Type  string          `json:"type"`
						Text  string          `json:"text"`
						ID    string          `json:"id"`
						Name  string          `json:"name"`
						Input json.RawMessage `json:"input"`
					}
					if json.Unmarshal(raw, &b) != nil {
						continue
					}
					switch b.Type {
					case "text":
						if strings.TrimSpace(b.Text) != "" {
							out = append(out, seedContentBlock{Type: "text", Text: b.Text})
						}
					case "tool_use":
						if b.ID == "" || b.Name == "" {
							continue
						}
						in := b.Input
						if len(bytes.TrimSpace(in)) == 0 {
							in = json.RawMessage(`{}`)
						}
						out = append(out, seedContentBlock{Type: "tool_use", ID: b.ID, Name: b.Name, Input: in})
						stopReason = "tool_use"
					}
				}
			}
			if len(out) == 0 {
				continue
			}
			u := uuid.NewString()
			if stopReason == "tool_use" {
				prevAssistantToolUUID = u
			}
			appendRow(map[string]any{
				"parentUuid":  nullableUUID(prev),
				"isSidechain": false,
				"message": map[string]any{
					"id":            "msg_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
					"type":          "message",
					"role":          "assistant",
					"content":       out,
					"model":         model,
					"stop_reason":   stopReason,
					"stop_sequence": nil,
					"usage": map[string]any{
						"input_tokens":                0,
						"output_tokens":               0,
						"cache_creation_input_tokens": 0,
						"cache_read_input_tokens":     0,
					},
					"stop_details": nil,
				},
				"apiBlockIndex":        0,
				"requestRef":           uuid.NewString(),
				"requestedModel":       model,
				"promptCacheRequested": "5m",
				"type":                 "assistant",
				"uuid":                 u,
				"timestamp":            nextTS(),
				"effort":               "high",
				"perTurnEffort":        nil,
				"madeBy":               "model",
				"userType":             "external",
				"entrypoint":           "sdk-cli",
				"cwd":                  cwdDir,
				"sessionId":            nativeID,
				"version":              version,
				"gitBranch":            "HEAD",
			})
			prev = u
		}
	}
	return rows
}

func nullableUUID(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// stripForeignThinkingSeed drops thinking / redacted_thinking blocks from the
// assistant rows of a transcript that was produced under another upstream
// account (G8). Those blocks are signed by the account that generated them and
// are rejected when replayed against a different account; text and tool_use
// blocks stay so the continuation keeps its history and tool pairing.
func stripForeignThinkingSeed(rows [][]byte) [][]byte {
	out := make([][]byte, 0, len(rows))
	for _, r := range rows {
		var m map[string]json.RawMessage
		if json.Unmarshal(r, &m) != nil {
			out = append(out, r)
			continue
		}
		var typ string
		_ = json.Unmarshal(m["type"], &typ)
		if typ != "assistant" {
			out = append(out, r)
			continue
		}
		var msg map[string]json.RawMessage
		if json.Unmarshal(m["message"], &msg) != nil {
			out = append(out, r)
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(msg["content"], &blocks) != nil {
			out = append(out, r)
			continue
		}
		kept := make([]json.RawMessage, 0, len(blocks))
		removed := false
		for _, b := range blocks {
			var h struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &h) == nil && (h.Type == "thinking" || h.Type == "redacted_thinking") {
				removed = true
				continue
			}
			kept = append(kept, b)
		}
		if !removed {
			out = append(out, r)
			continue
		}
		if len(kept) == 0 {
			// The row carried only thinking blocks; nothing caller-visible left.
			continue
		}
		rawContent, _ := json.Marshal(kept)
		msg["content"] = rawContent
		rawMsg, _ := json.Marshal(msg)
		m["message"] = rawMsg
		rawRow, err := json.Marshal(m)
		if err != nil {
			out = append(out, r)
			continue
		}
		out = append(out, rawRow)
	}
	return out
}

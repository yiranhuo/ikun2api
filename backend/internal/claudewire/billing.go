// Package claudewire verifies the Claude Code wire-level integrity fields
// carried by /v1/messages request bodies: the billing header line, the cch
// xxh64 checksum, and the cc_version fp3 fingerprint.
//
// The cch normalization is a byte-faithful port of
// experiments/cc353-mock/cch_probe.py (Scanner / normalize). It never
// re-serializes JSON: only the byte spans selected by the scanner are removed
// or emptied, so the hash is computed over the exact wire bytes.
package claudewire

import (
	"bytes"
	"encoding/json"
	"strings"
)

const billingHeaderName = "x-anthropic-billing-header:"

// BillingFields is the parsed form of the first billing header line found in
// the request's system blocks.
type BillingFields struct {
	Version    string            // cc_version value, e.g. 2.1.353.05d
	Semver     string            // first 3 dot-separated segments, e.g. 2.1.353
	Entrypoint string            // cc_entrypoint value
	CCH        string            // 5 chars after "cch=", "" when absent
	Raw        string            // whole line after the header name (no trailing \r)
	HasCCH     bool              // whether "cch=" appears in Raw
	Fields     map[string]string // all cc_* label key/value pairs
}

// systemTextBlocks returns the text of every system block that carries a
// string text field, in wire order. A bare string system value is treated as
// a single text block.
func systemTextBlocks(body []byte) []string {
	var doc struct {
		System json.RawMessage `json:"system"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	raw := bytes.TrimSpace(doc.System)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil
		}
		return []string{s}
	}
	if raw[0] != '[' {
		return nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	out := make([]string, 0, len(blocks))
	for _, b := range blocks {
		b = bytes.TrimSpace(b)
		if len(b) == 0 || b[0] != '{' {
			continue
		}
		var blk struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if err := json.Unmarshal(b, &blk); err != nil {
			continue
		}
		if blk.Type != "" && blk.Type != "text" {
			continue
		}
		if blk.Text == nil {
			continue
		}
		out = append(out, *blk.Text)
	}
	return out
}

// billingFirstLine returns the first line of text without a trailing \r.
func firstLineOf(text string) string {
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSuffix(text, "\r")
}

// firstBillingText returns the full text of the first system block whose
// first line starts with the billing header name.
func firstBillingText(body []byte) (string, bool) {
	for _, text := range systemTextBlocks(body) {
		line := firstLineOf(text)
		if !strings.HasPrefix(line, billingHeaderName) {
			continue
		}
		return text, true
	}
	return "", false
}

// ParseBillingFromBody finds the first system block whose first line starts
// with "x-anthropic-billing-header:" and parses that header line.
//
// The line after the header name becomes Raw. It is split on ';', each
// segment is TrimSpace'd and split on its first '='; segments without '='
// are ignored, and only keys beginning with "cc_" are stored in Fields with
// their values trimmed. Version/Entrypoint come from cc_version and
// cc_entrypoint, Semver is the first three dot-separated segments of
// Version. cch is the five bytes following the first "cch=" in Raw.
func ParseBillingFromBody(body []byte) (BillingFields, bool) {
	text, ok := firstBillingText(body)
	if !ok {
		return BillingFields{}, false
	}
	line := firstLineOf(text)
	raw := strings.TrimPrefix(line, billingHeaderName)

	bf := BillingFields{
		Raw:    raw,
		Fields: make(map[string]string),
	}
	for _, seg := range strings.Split(raw, ";") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		k, v, found := strings.Cut(seg, "=")
		if !found {
			continue
		}
		k = strings.TrimSpace(k)
		if !strings.HasPrefix(k, "cc_") {
			continue
		}
		bf.Fields[k] = strings.TrimSpace(v)
	}
	bf.Version = bf.Fields["cc_version"]
	bf.Entrypoint = bf.Fields["cc_entrypoint"]
	bf.Semver = semverOf(bf.Version)
	if i := strings.Index(raw, "cch="); i >= 0 {
		bf.HasCCH = true
		rest := raw[i+len("cch="):]
		if len(rest) > 5 {
			rest = rest[:5]
		}
		bf.CCH = rest
	}
	return bf, true
}

// semverOf returns the first three dot-separated segments of version.
func semverOf(version string) string {
	if version == "" {
		return ""
	}
	parts := strings.Split(version, ".")
	if len(parts) > 3 {
		parts = parts[:3]
	}
	return strings.Join(parts, ".")
}

// cchDecodedOffset returns the byte offset, inside the decoded billing text,
// of the five cch bytes (the byte right after the first "cch=" in the Raw
// billing line). ok is false when there is no "cch=".
func cchDecodedOffset(line string) (int, bool) {
	raw := strings.TrimPrefix(line, billingHeaderName)
	i := strings.Index(raw, "cch=")
	if i < 0 {
		return 0, false
	}
	return len(billingHeaderName) + i + len("cch="), true
}

// locateRawStringToken finds the first JSON string literal in body whose
// decoded value equals want and returns the offset of its first content byte
// (the byte after the opening quote) along with the content length.
//
// It walks JSON string tokens in a single linear pass and only decodes tokens
// long enough to possibly equal want.
func locateRawStringToken(body []byte, want string) (contentStart, contentEnd int, ok bool) {
	if len(want) == 0 {
		return 0, 0, false
	}
	for i := 0; i < len(body); {
		if body[i] != '"' {
			i++
			continue
		}
		open := i
		j := i + 1
		for j < len(body) {
			c := body[j]
			if c == '\\' {
				j += 2
				continue
			}
			if c == '"' {
				break
			}
			j++
		}
		if j >= len(body) {
			return 0, 0, false
		}
		// A decoded string can never be longer than its raw token content.
		if j-(open+1) >= len(want) {
			var decoded string
			if err := json.Unmarshal(body[open:j+1], &decoded); err == nil && decoded == want {
				return open + 1, j, true
			}
		}
		i = j + 1
	}
	return 0, 0, false
}

// rawOffsetForDecoded walks raw JSON string content (quotes excluded) and
// returns the raw index of the byte that begins the decoded byte at target.
// ok is false when target falls inside a multi-byte escape or past the end.
func rawOffsetForDecoded(raw []byte, target int) (int, bool) {
	dec, k := 0, 0
	for k < len(raw) {
		if dec == target {
			return k, true
		}
		if raw[k] == '\\' {
			n, r, valid := decodeEscapeLen(raw[k:])
			if !valid || dec+n > target {
				return 0, false
			}
			dec += n
			k += r
			continue
		}
		dec++
		k++
	}
	if dec == target {
		return k, true
	}
	return 0, false
}

// decodeEscapeLen returns the decoded byte length and raw byte length of the
// JSON escape sequence starting at raw[0] (which must be '\\'). Surrogate
// pairs decode to 4 UTF-8 bytes; lone surrogates decode to U+FFFD (3 bytes),
// matching encoding/json.
func decodeEscapeLen(raw []byte) (decoded, consumed int, ok bool) {
	if len(raw) < 2 || raw[0] != '\\' {
		return 0, 0, false
	}
	switch raw[1] {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return 1, 2, true
	case 'u':
		if len(raw) < 6 {
			return 0, 0, false
		}
		cp := hex4(raw[2:6])
		if cp < 0 {
			return 0, 0, false
		}
		if cp >= 0xD800 && cp <= 0xDBFF && len(raw) >= 12 && raw[6] == '\\' && raw[7] == 'u' {
			lo := hex4(raw[8:12])
			if lo >= 0xDC00 && lo <= 0xDFFF {
				// Valid surrogate pair: one 4-byte UTF-8 rune.
				return 4, 12, true
			}
		}
		switch {
		case cp < 0x80:
			return 1, 6, true
		case cp < 0x800:
			return 2, 6, true
		default:
			// 3-byte UTF-8 rune; a lone surrogate is replaced by U+FFFD.
			return 3, 6, true
		}
	}
	// Invalid escapes make encoding/json reject the string token, so callers
	// never reach here with a valid token.
	return 0, 0, false
}

func hex4(b []byte) int {
	v := 0
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= int(c - '0')
		case c >= 'a' && c <= 'f':
			v |= int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= int(c-'A') + 10
		default:
			return -1
		}
	}
	return v
}

// isLowerHex reports whether b is exactly five lowercase hex digits.
func isLowerHex(b []byte) bool {
	if len(b) != cchLength {
		return false
	}
	for _, c := range b {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// cchDigitsRawOffset maps the decoded cch digit offset of the billing text
// back to an absolute offset inside body's raw bytes. The bytes at the
// returned offset are guaranteed to be the five literal lowercase hex
// characters (never part of an escape sequence).
func cchDigitsRawOffset(body []byte, text string, decodedOffset int) (int, bool) {
	start, end, ok := locateRawStringToken(body, text)
	if !ok {
		return 0, false
	}
	raw := body[start:end]
	rawOff, ok := rawOffsetForDecoded(raw, decodedOffset)
	if !ok {
		return 0, false
	}
	if rawOff+cchLength > len(raw) {
		return 0, false
	}
	if !isLowerHex(raw[rawOff : rawOff+cchLength]) {
		return 0, false
	}
	// Guard against the target landing on an escape byte of a larger
	// sequence (rawOffsetForDecoded already refuses splits inside escapes).
	if body[start+rawOff] == '\\' {
		return 0, false
	}
	return start + rawOff, true
}

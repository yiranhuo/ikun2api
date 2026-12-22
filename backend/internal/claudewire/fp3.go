package claudewire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf16"
)

// fp3Picks are the UTF-16 code-unit indexes sampled from a candidate user
// text (verify_cc_version.PICKS).
var fp3Picks = [...]int{4, 7, 20}

// syntheticUserPrefix is the wrapper the CLI puts around stdin frames flagged
// isSynthetic; such messages are hashed as the empty string.
const syntheticUserPrefix = "[MESSAGE FROM NON-USER SOURCE - NOT USER INPUT]\n"

// fp3Of computes the 3-hex fingerprint for one candidate text and version:
//
//	sha256(FP3Salt + picks + version).hexdigest()[:3]
//
// where picks is the concatenation of the UTF-16 code units at indexes
// 4, 7, 20 of text, each rendered as the Unicode character with that code
// unit as its value (chr(unit) in Python), and "0" for an out-of-range
// index. Picks is returned alongside for diagnostics/tests.
func fp3Of(text, version string) (fp3, picks string) {
	units := utf16.Encode([]rune(text))
	var b strings.Builder
	b.Grow(len(FP3Salt) + len(fp3Picks) + len(version))
	b.WriteString(FP3Salt)
	for _, idx := range fp3Picks {
		if idx < len(units) {
			b.WriteRune(rune(units[idx]))
		} else {
			b.WriteByte('0')
		}
	}
	picks = b.String()[len(FP3Salt):]
	b.WriteString(version)
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:3], picks
}

// userTexts returns the fp3 candidate texts of body: for every messages[]
// element whose role is "user", the whole content when it is a JSON string,
// or the text of every {"type":"text","text":...} block when content is an
// array (a missing/non-string text counts as ""). Other roles and malformed
// bodies yield no candidates.
func userTexts(body []byte) []string {
	var doc struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	var out []string
	for _, rawMsg := range doc.Messages {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(rawMsg, &msg); err != nil || msg.Role != "user" {
			continue
		}
		content := msg.Content
		if len(content) == 0 {
			continue
		}
		switch content[0] {
		case '"':
			var s string
			if err := json.Unmarshal(content, &s); err == nil {
				out = append(out, s)
			}
		case '[':
			var blocks []json.RawMessage
			if err := json.Unmarshal(content, &blocks); err != nil {
				continue
			}
			for _, rawBlk := range blocks {
				var blk struct {
					Type string  `json:"type"`
					Text *string `json:"text"`
				}
				if err := json.Unmarshal(rawBlk, &blk); err != nil {
					continue
				}
				if blk.Type != "text" {
					continue
				}
				if blk.Text == nil {
					out = append(out, "")
				} else {
					out = append(out, *blk.Text)
				}
			}
		}
	}
	return out
}

// VerifyFP3 recomputes the fp3 fingerprint from the candidate user texts and
// compares it with the observed third segment of billing.Version (the 3 hex
// chars after "2.1.353.").
//
// Candidates are tried in wire order; if any candidate starts with the
// synthetic user prefix, the empty string is additionally tried last. got is
// the observed suffix ("" when billing.Version has no fourth segment); want
// is the computed fp3 of the matching candidate, or of the first candidate
// when none matches or there are no candidates. ok is true only on a match.
func VerifyFP3(body []byte, billing BillingFields) (got, want string, ok bool) {
	got = versionSuffix(billing.Version)
	cands := userTexts(body)
	for _, t := range cands {
		if strings.HasPrefix(t, syntheticUserPrefix) {
			cands = append(cands, "")
			break
		}
	}
	if len(cands) == 0 {
		return got, "", false
	}
	first, _ := fp3Of(cands[0], billing.Semver)
	for _, t := range cands {
		fp3, _ := fp3Of(t, billing.Semver)
		if fp3 == got {
			return got, fp3, true
		}
	}
	return got, first, false
}

// versionSuffix returns the observed fp3 segment of a cc_version value:
// everything after the third dot-separated prefix (e.g. "2.1.353.05d" ->
// "05d"). It returns "" when version has fewer than four segments or the
// fourth segment is not three lowercase hex digits.
func versionSuffix(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) < 4 {
		return ""
	}
	suffix := parts[3]
	if len(suffix) != 3 {
		return ""
	}
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return suffix
}

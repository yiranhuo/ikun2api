package claudewire

import (
	"fmt"
	"sort"

	"github.com/cespare/xxhash/v2"
)

const (
	// CCHSeed is the xxh64 seed used for the Anthropic cch checksum.
	CCHSeed uint64 = 0x4d659218e32a3268
	// FP3Salt is the salt prepended to the picked UTF-16 code units for fp3.
	FP3Salt = "59cf53e54c78"

	cchLength = 5
	cchZero   = "00000"
)

// excludedKey reports whether a raw JSON key token (quotes included) is one of
// the dispatch-only members removed from the cch hash view.
func excludedKey(key []byte) bool {
	switch string(key) {
	case `"max_tokens"`, `"fallbacks"`, `"fallback_credit_token"`:
		return true
	}
	return false
}

type cchEdit struct {
	start int
	end   int
}

type cchMember struct {
	start       int
	end         int
	commaBefore int
	commaAfter  int
	excluded    bool
}

// cchScanner is a byte-level JSON scanner that records edits against the
// original body instead of producing a DOM. It is a direct port of
// experiments/cc353-mock/cch_probe.py's Scanner class.
type cchScanner struct {
	b     []byte
	pos   int
	edits []cchEdit
}

func (s *cchScanner) skipWS() {
	for s.pos < len(s.b) {
		switch s.b[s.pos] {
		case ' ', '\t', '\r', '\n':
			s.pos++
		default:
			return
		}
	}
}

// parseString advances past a JSON string token and returns its raw span
// [start, end) including both quotes. A backslash skips the next byte, exactly
// like Python's `self.pos += 2`.
func (s *cchScanner) parseString() (int, int, error) {
	if s.pos >= len(s.b) || s.b[s.pos] != '"' {
		return 0, 0, fmt.Errorf("claudewire: missing JSON string at byte %d", s.pos)
	}
	start := s.pos
	s.pos++
	for s.pos < len(s.b) {
		switch s.b[s.pos] {
		case '\\':
			s.pos += 2
		case '"':
			s.pos++
			return start, s.pos, nil
		default:
			s.pos++
		}
	}
	return 0, 0, fmt.Errorf("claudewire: unterminated JSON string at byte %d", start)
}

func (s *cchScanner) parseValue(collect bool) error {
	s.skipWS()
	if s.pos >= len(s.b) {
		return fmt.Errorf("claudewire: missing JSON value at byte %d", s.pos)
	}
	switch s.b[s.pos] {
	case '{':
		return s.parseObject(collect)
	case '[':
		return s.parseArray(collect)
	case '"':
		_, _, err := s.parseString()
		return err
	}
	start := s.pos
	for s.pos < len(s.b) && !isValueDelimiter(s.b[s.pos]) {
		s.pos++
	}
	if s.pos == start {
		return fmt.Errorf("claudewire: missing JSON value at byte %d", start)
	}
	return nil
}

func isValueDelimiter(c byte) bool {
	switch c {
	case ',', '}', ']', ' ', '\t', '\r', '\n':
		return true
	}
	return false
}

func (s *cchScanner) parseObject(collect bool) error {
	s.pos++ // '{'
	s.skipWS()
	if s.pos >= len(s.b) {
		return fmt.Errorf("claudewire: missing object end at byte %d", s.pos)
	}
	if s.b[s.pos] == '}' {
		s.pos++
		return nil
	}
	var members []cchMember
	commaBefore := -1
	for {
		s.skipWS()
		memberStart := s.pos
		ks, ke, err := s.parseString()
		if err != nil {
			return err
		}
		s.skipWS()
		if s.pos >= len(s.b) || s.b[s.pos] != ':' {
			return fmt.Errorf("claudewire: missing object colon at byte %d", s.pos)
		}
		s.pos++
		s.skipWS()

		key := s.b[ks:ke]
		excluded := collect && excludedKey(key)
		if collect && string(key) == `"model"` && s.pos < len(s.b) && s.b[s.pos] == '"' {
			vs, ve, err := s.parseString()
			if err != nil {
				return err
			}
			// Empty the string content, keeping the quotes.
			s.edits = append(s.edits, cchEdit{start: vs + 1, end: ve - 1})
		} else if err := s.parseValue(collect && !excluded); err != nil {
			return err
		}
		memberEnd := s.pos
		s.skipWS()
		commaAfter := -1
		if s.pos < len(s.b) && s.b[s.pos] == ',' {
			commaAfter = s.pos
			s.pos++
		}
		members = append(members, cchMember{
			start:       memberStart,
			end:         memberEnd,
			commaBefore: commaBefore,
			commaAfter:  commaAfter,
			excluded:    excluded,
		})
		if commaAfter >= 0 {
			commaBefore = commaAfter
			continue
		}
		if s.pos >= len(s.b) || s.b[s.pos] != '}' {
			return fmt.Errorf("claudewire: missing object end at byte %d", s.pos)
		}
		s.pos++
		break
	}
	if collect {
		s.excludeMembers(members)
	}
	return nil
}

// excludeMembers mirrors cch_probe.Scanner.exclude_members, including its
// trailing-comma quirks for runs of consecutive excluded members.
func (s *cchScanner) excludeMembers(members []cchMember) {
	for start := 0; start < len(members); {
		if !members[start].excluded {
			start++
			continue
		}
		end := start
		for end+1 < len(members) && members[end+1].excluded {
			end++
		}
		switch {
		case end+1 < len(members):
			// A non-excluded member follows: swallow the run plus its last comma.
			s.edits = append(s.edits, cchEdit{start: members[start].start, end: members[end].commaAfter + 1})
		case start > 0 && end > start:
			// Run of 2+ excluded members at the very end: the comma before the
			// run is left in place (pointer-tracking artifact, kept on purpose).
			s.edits = append(s.edits, cchEdit{start: members[start].start, end: members[end].end})
		case start > 0:
			// Single excluded member at the very end: drop the preceding comma too.
			s.edits = append(s.edits, cchEdit{start: members[start].commaBefore, end: members[end].end})
		default:
			// Everything is excluded.
			s.edits = append(s.edits, cchEdit{start: members[start].start, end: members[end].end})
		}
		start = end + 1
	}
}

func (s *cchScanner) parseArray(collect bool) error {
	s.pos++ // '['
	s.skipWS()
	if s.pos >= len(s.b) {
		return fmt.Errorf("claudewire: missing array end at byte %d", s.pos)
	}
	if s.b[s.pos] == ']' {
		s.pos++
		return nil
	}
	for {
		if err := s.parseValue(collect); err != nil {
			return err
		}
		s.skipWS()
		if s.pos >= len(s.b) {
			return fmt.Errorf("claudewire: missing array end at byte %d", s.pos)
		}
		switch s.b[s.pos] {
		case ',':
			s.pos++
		case ']':
			s.pos++
			return nil
		default:
			return fmt.Errorf("claudewire: missing array end at byte %d", s.pos)
		}
	}
}

// NormalizeCCHInput reproduces cch_probe.normalize: it scans the body at the
// byte level and returns a copy with
//
//  1. every object member whose key is exactly "model" and whose value is a
//     JSON string emptied (quotes kept), in objects at any depth that are not
//     themselves inside an excluded member; and
//  2. every object member keyed "max_tokens", "fallbacks" or
//     "fallback_credit_token" removed as a whole, with the same comma handling
//     as cch_probe.Scanner.exclude_members.
//
// No other byte is touched and the body is never re-serialized. edits are
// sorted by (start, end) and spliced in a single linear pass.
func NormalizeCCHInput(body []byte) ([]byte, error) {
	s := &cchScanner{b: body}
	if err := s.parseValue(true); err != nil {
		return nil, err
	}
	s.skipWS()
	if s.pos != len(body) {
		return nil, fmt.Errorf("claudewire: trailing data at byte %d", s.pos)
	}
	edits := append([]cchEdit(nil), s.edits...)
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start < edits[j].start
		}
		return edits[i].end < edits[j].end
	})
	out := make([]byte, 0, len(body))
	last := 0
	for _, e := range edits {
		if e.start < last || e.end > len(body) || e.start > e.end {
			return nil, fmt.Errorf("claudewire: overlapping normalization edit at byte %d", e.start)
		}
		out = append(out, body[last:e.start]...)
		last = e.end
	}
	out = append(out, body[last:]...)
	return out, nil
}

// RecomputeCCH zeroes the five cch bytes of the billing header line inside
// body, normalizes the result and returns the expected cch value:
// fmt.Sprintf("%05x", xxh64(norm, CCHSeed) & 0xFFFFF).
//
// Only the five cch bytes of a private copy are changed; other bytes are never
// rewritten. ok is false when body has no billing cch, when the cch slot
// cannot be located as literal bytes in the raw JSON, or when the body cannot
// be normalized.
func RecomputeCCH(body []byte) (want string, ok bool) {
	text, found := firstBillingText(body)
	if !found {
		return "", false
	}
	decOff, found := cchDecodedOffset(firstLineOf(text))
	if !found {
		return "", false
	}
	off, found := cchDigitsRawOffset(body, text, decOff)
	if !found {
		return "", false
	}
	unsigned := make([]byte, len(body))
	copy(unsigned, body)
	copy(unsigned[off:off+cchLength], cchZero)
	norm, err := NormalizeCCHInput(unsigned)
	if err != nil {
		return "", false
	}
	h := xxhash.NewWithSeed(CCHSeed)
	_, _ = h.Write(norm)
	return fmt.Sprintf("%05x", h.Sum64()&0xFFFFF), true
}

// VerifyCCH reports the observed cch value (from the billing line) and the
// recomputed value. ok is true only when body carries a cch and it matches.
func VerifyCCH(body []byte) (got, want string, ok bool) {
	billing, found := ParseBillingFromBody(body)
	if !found || !billing.HasCCH {
		return "", "", false
	}
	want, recomputed := RecomputeCCH(body)
	if !recomputed {
		return billing.CCH, "", false
	}
	return billing.CCH, want, billing.CCH == want
}

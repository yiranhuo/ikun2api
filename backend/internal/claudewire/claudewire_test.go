package claudewire

// Test fixtures in testdata/ are verbatim copies of Claude Code /v1/messages
// request bodies captured in the cc353 experiment. Sources:
//
//   cc353-mock_raw.bg_005_cli.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-mock/raw.bg/005_v1_messages_beta=true.raw
//   cc353-mock_raw.bg_008_cli.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-mock/raw.bg/008_v1_messages_beta=true.raw
//   cc353-mock_raw.disp2_006_sdk-cli-nocch.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-mock/raw.disp2/006_v1_messages_beta=true.raw
//   cc353-mock_raw.sdk1_001_sdk-ts.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-mock/raw.sdk1/001_v1_messages_beta=true.raw
//   cc353-mock_raw.tnt_007_claude-desktop.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-mock/raw.tnt/007_v1_messages_beta=true.raw
//   cc353-mock_raw.tnt_008_claude-vscode.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-mock/raw.tnt/008_v1_messages_beta=true.raw
//   cc353-telemetry_raw.disp353_046_claude-desktop-3p.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-telemetry/raw.disp353/046_api.anthropic.com__v1_messages_beta=true.raw
//   cc353-telemetry_raw.disp353_055_claude-desktop-3p.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-telemetry/raw.disp353/055_api.anthropic.com__v1_messages_beta=true.raw
//   cc353-telemetry_raw.envm_012_sdk-cli-workload.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-telemetry/raw.envm/012_api.anthropic.com__v1_messages_beta=true.raw
//   cc353-telemetry_raw.sdkvc1_005_sdk-ts.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-telemetry/raw.sdkvc1/005_api.anthropic.com__v1_messages_beta=true.raw
//   cc353-telemetry_raw.sp1_031_sdk-cli.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-telemetry/raw.sp1/031_api.anthropic.com__v1_messages_beta=true.raw
//   cc353-telemetry_raw.tags1_020_sdk-cli-nocch.raw
//     /Volumes/EXT/project/personal/cc研究/experiments/cc353-telemetry/raw.tags1/020_api.anthropic.com__v1_messages_beta=true.raw
//
// Expected values below (cch, fp3 suffix, normalized length and sha256) were
// produced with experiments/cc353-mock/cch_probe.py and
// experiments/cc353-static/verify_cc_version.py.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/cespare/xxhash/v2"
)

type fixtureCase struct {
	file       string
	entrypoint string
	version    string
	cch        string // "" when the billing line has no cch=
	fp3        string
	raw        string
}

var fixtureCases = []fixtureCase{
	{
		file:       "cc353-mock_raw.bg_005_cli.raw",
		entrypoint: "cli",
		version:    "2.1.353.05d",
		cch:        "5f74b",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=cli; cch=5f74b; cc_prompt_id=2ca7a5e8-899a-4f81-a711-80d1b3eba9c4; cc_turn_origin=human; cc_prompt_index=1; cc_turn_index=1;",
	},
	{
		file:       "cc353-mock_raw.bg_008_cli.raw",
		entrypoint: "cli",
		version:    "2.1.353.8bf",
		cch:        "9ec43",
		fp3:        "8bf",
		raw:        " cc_version=2.1.353.8bf; cc_entrypoint=cli; cch=9ec43;",
	},
	{
		file:       "cc353-mock_raw.disp2_006_sdk-cli-nocch.raw",
		entrypoint: "sdk-cli",
		version:    "2.1.353.cc7",
		cch:        "",
		fp3:        "cc7",
		raw:        " cc_version=2.1.353.cc7; cc_entrypoint=sdk-cli; cc_gateway=env;",
	},
	{
		file:       "cc353-mock_raw.sdk1_001_sdk-ts.raw",
		entrypoint: "sdk-ts",
		version:    "2.1.353.05d",
		cch:        "185db",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=sdk-ts; cch=185db; cc_prompt_id=c47e19a2-2a23-4bf4-a03a-0b31d9d82782; cc_turn_origin=sdk; cc_prompt_index=0; cc_turn_index=1;",
	},
	{
		file:       "cc353-mock_raw.tnt_007_claude-desktop.raw",
		entrypoint: "claude-desktop",
		version:    "2.1.353.05d",
		cch:        "2f857",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=claude-desktop; cch=2f857; cc_prompt_id=a79daec0-b11e-4dac-91f1-ca7fd754f801; cc_turn_origin=sdk; cc_prompt_index=0; cc_turn_index=1;",
	},
	{
		file:       "cc353-mock_raw.tnt_008_claude-vscode.raw",
		entrypoint: "claude-vscode",
		version:    "2.1.353.05d",
		cch:        "0ea0f",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=claude-vscode; cch=0ea0f; cc_prompt_id=0ca3dab1-96cc-4a1f-a04c-39852690a92c; cc_turn_origin=sdk; cc_prompt_index=0; cc_turn_index=1;",
	},
	{
		file:       "cc353-telemetry_raw.disp353_046_claude-desktop-3p.raw",
		entrypoint: "claude-desktop-3p",
		version:    "2.1.353.564",
		cch:        "e9717",
		fp3:        "564",
		raw:        " cc_version=2.1.353.564; cc_entrypoint=claude-desktop-3p; cch=e9717; cc_dispatch_entrypoint=claude-desktop-3p;",
	},
	{
		file:       "cc353-telemetry_raw.disp353_055_claude-desktop-3p.raw",
		entrypoint: "claude-desktop-3p",
		version:    "2.1.353.05d",
		cch:        "6d519",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=claude-desktop-3p; cch=6d519; cc_prompt_id=e8fd3edc-e5e6-42e7-97ba-7dcc89c712d9; cc_turn_origin=sdk; cc_prompt_index=0; cc_turn_index=1;",
	},
	{
		file:       "cc353-telemetry_raw.envm_012_sdk-cli-workload.raw",
		entrypoint: "sdk-cli",
		version:    "2.1.353.05d",
		cch:        "b729a",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=sdk-cli; cch=b729a; cc_workload=cron; cc_prev_req=req_mock0007; cc_prompt_id=a06cc1f0-b4ec-4102-ae10-7c045df859f4; cc_turn_origin=scheduled; cc_prompt_index=0; cc_turn_index=2; cc_scheduled_run=true;",
	},
	{
		file:       "cc353-telemetry_raw.sdkvc1_005_sdk-ts.raw",
		entrypoint: "sdk-ts",
		version:    "2.1.353.a0a",
		cch:        "d9f9e",
		fp3:        "a0a",
		raw:        " cc_version=2.1.353.a0a; cc_entrypoint=sdk-ts; cch=d9f9e;",
	},
	{
		file:       "cc353-telemetry_raw.sp1_031_sdk-cli.raw",
		entrypoint: "sdk-cli",
		version:    "2.1.353.05d",
		cch:        "93601",
		fp3:        "05d",
		raw:        " cc_version=2.1.353.05d; cc_entrypoint=sdk-cli; cch=93601; cc_prompt_id=84cfbfbc-b24c-4d80-b4db-fd2deb7d377d; cc_turn_origin=sdk; cc_prompt_index=0; cc_turn_index=1;",
	},
	{
		file:       "cc353-telemetry_raw.tags1_020_sdk-cli-nocch.raw",
		entrypoint: "sdk-cli",
		version:    "2.1.354.023",
		cch:        "",
		fp3:        "023",
		raw:        " cc_version=2.1.354.023; cc_entrypoint=sdk-cli; cc_gateway=1;",
	},
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return body
}

// TestFixturesVerifyBody runs VerifyBody over every testdata fixture and
// asserts the recorded outcome: cch matches for the ten cch captures, cch is
// absent (and VerifyCCH/RecomputeCCH do not panic or error) for the two no_cch
// captures, fp3 matches for all twelve, and the parsed billing fields agree
// with the oracle.
func TestFixturesVerifyBody(t *testing.T) {
	semvers := map[string]int{}
	for _, tc := range fixtureCases {
		tc := tc
		t.Run(tc.file, func(t *testing.T) {
			body := readFixture(t, tc.file)

			billing, ok := ParseBillingFromBody(body)
			if !ok {
				t.Fatalf("ParseBillingFromBody: no billing header found")
			}
			if billing.Raw != tc.raw {
				t.Errorf("Raw mismatch:\n got %q\nwant %q", billing.Raw, tc.raw)
			}
			if billing.Entrypoint != tc.entrypoint {
				t.Errorf("Entrypoint = %q, want %q", billing.Entrypoint, tc.entrypoint)
			}
			if billing.Version != tc.version {
				t.Errorf("Version = %q, want %q", billing.Version, tc.version)
			}
			wantSemver := tc.version[:strings.LastIndex(tc.version, ".")]
			if billing.Semver != wantSemver {
				t.Errorf("Semver = %q, want %q", billing.Semver, wantSemver)
			}
			if billing.HasCCH != (tc.cch != "") {
				t.Errorf("HasCCH = %v, want %v", billing.HasCCH, tc.cch != "")
			}
			if billing.CCH != tc.cch {
				t.Errorf("CCH = %q, want %q", billing.CCH, tc.cch)
			}
			if billing.Version != "" {
				if billing.Fields["cc_version"] != billing.Version {
					t.Errorf("Fields[cc_version] = %q, want %q", billing.Fields["cc_version"], billing.Version)
				}
				if billing.Fields["cc_entrypoint"] != billing.Entrypoint {
					t.Errorf("Fields[cc_entrypoint] = %q, want %q", billing.Fields["cc_entrypoint"], billing.Entrypoint)
				}
				for k := range billing.Fields {
					if !strings.HasPrefix(k, "cc_") {
						t.Errorf("Fields contains non-cc_ key %q", k)
					}
				}
				semvers[billing.Semver]++
			}

			// VerifyCCH / RecomputeCCH must never panic and must agree with
			// the presence of cch.
			got, want, cchOK := VerifyCCH(body)
			if tc.cch == "" {
				if cchOK || got != "" || want != "" {
					t.Errorf("no-cch fixture: VerifyCCH = (%q, %q, %v), want (\"\", \"\", false)", got, want, cchOK)
				}
				if v, ok := RecomputeCCH(body); ok || v != "" {
					t.Errorf("no-cch fixture: RecomputeCCH = (%q, %v), want (\"\", false)", v, ok)
				}
				// Normalization of the untouched body must still succeed.
				if _, err := NormalizeCCHInput(body); err != nil {
					t.Errorf("no-cch fixture: NormalizeCCHInput: %v", err)
				}
			} else {
				if !cchOK {
					t.Errorf("VerifyCCH = (%q, %q, %v), want ok", got, want, cchOK)
				}
				if got != tc.cch {
					t.Errorf("VerifyCCH got = %q, want %q", got, tc.cch)
				}
				if want != tc.cch {
					t.Errorf("VerifyCCH want = %q, want %q", want, tc.cch)
				}
			}

			fpGot, fpWant, fpOK := VerifyFP3(body, billing)
			if !fpOK {
				t.Errorf("VerifyFP3 = (%q, %q, %v), want ok", fpGot, fpWant, fpOK)
			}
			if fpGot != tc.fp3 {
				t.Errorf("VerifyFP3 got = %q, want %q", fpGot, tc.fp3)
			}
			if fpWant != tc.fp3 {
				t.Errorf("VerifyFP3 want = %q, want %q", fpWant, tc.fp3)
			}

			r := VerifyBody(body)
			if !r.HasBilling {
				t.Errorf("Report.HasBilling = false, want true")
			}
			if r.CCHPresent != (tc.cch != "") {
				t.Errorf("Report.CCHPresent = %v, want %v", r.CCHPresent, tc.cch != "")
			}
			if tc.cch != "" {
				if !r.CCHMatch {
					t.Errorf("Report.CCHMatch = false, want true (got=%q want=%q reasons=%v)", r.Got, r.Want, r.Reasons)
				}
				if r.Got != tc.cch || r.Want != tc.cch {
					t.Errorf("Report Got/Want = %q/%q, want %q/%q", r.Got, r.Want, tc.cch, tc.cch)
				}
			} else {
				if r.CCHMatch {
					t.Errorf("Report.CCHMatch = true for no-cch fixture")
				}
				if r.Got != "" || r.Want != "" {
					t.Errorf("Report Got/Want = %q/%q, want empty", r.Got, r.Want)
				}
				if !hasReason(r.Reasons, "no cch") {
					t.Errorf("Report.Reasons = %v, want an explanation about the missing cch", r.Reasons)
				}
			}
			if !r.FP3Match {
				t.Errorf("Report.FP3Match = false, want true (reasons=%v)", r.Reasons)
			}
			if len(r.Reasons) != 0 && tc.cch != "" {
				t.Errorf("Report.Reasons = %v, want empty for a fully valid capture", r.Reasons)
			}
		})
	}
	if len(semvers) == 0 {
		t.Errorf("no fixtures exercised")
	}
}

func hasReason(reasons []string, needle string) bool {
	for _, r := range reasons {
		if strings.Contains(r, needle) {
			return true
		}
	}
	return false
}

type normVector struct {
	name string
	in   string
	out  string
	hash string // full 64-bit xxh64(norm, CCHSeed) as %016x
	want string // expected lowercase 5-char cch
}

var normVectors = []normVector{
	{"top-level model and max_tokens", `{"model":"claude-x","max_tokens":100,"messages":[]}`, `{"model":"","messages":[]}`, "4148f79c8e6b93fa", "b93fa"},
	{"excluded run inside object keeps trailing comma", `{"a":1,"max_tokens":1,"fallbacks":[]}`, `{"a":1,}`, "3bef0e4a35fd695e", "d695e"},
	{"nested model inside array", `{"a":[1,2,{"model":"deep","b":3}],"max_tokens":1}`, `{"a":[1,2,{"model":"","b":3}]}`, "13dc06d9acb791b6", "791b6"},
	{"alternating excluded members", `{"a":1,"fallbacks":2,"b":3,"max_tokens":4,"c":5,"fallback_credit_token":6}`, `{"a":1,"b":3,"c":5}`, "9c5e596f5fc2e501", "2e501"},
	{"excluded tail keeps preceding comma", `{"a":1,"fallbacks":2,"max_tokens":4}`, `{"a":1,}`, "3bef0e4a35fd695e", "d695e"},
	{"string contents untouched", `{"msg":"\"model\":\"fake\" max_tokens fallbacks","model":"x"}`, `{"msg":"\"model\":\"fake\" max_tokens fallbacks","model":""}`, "0766fc2fec00d3f9", "0d3f9"},
	{"tools schema property model is an object, nested x.model emptied", `{"tools":[{"input_schema":{"properties":{"model":{"type":"string","description":"x"},"x":{"model":"inner"}}}}],"max_tokens":5}`, `{"tools":[{"input_schema":{"properties":{"model":{"type":"string","description":"x"},"x":{"model":""}}}}]}`, "6e3540a63de290ce", "290ce"},
	{"escaped quotes and backslashes in strings", `{"s":"a\"b","t":"\\\" model \\\"","model":"m"}`, `{"s":"a\"b","t":"\\\" model \\\"","model":""}`, "a97190416e5d14ff", "d14ff"},
	{"double backslash before closing quote", `{"s":"\\\\","model":"z"}`, `{"s":"\\\\","model":""}`, "154979eaf0ce0368", "e0368"},
	{"whitespace preserved around emptied model", `{ "model" : "abc" , "max_tokens" : 5 }`, `{ "model" : ""  }`, "a0640a4bdda01814", "01814"},
	{"top-level array with strings and numbers", `[{"model":"a","max_tokens":1}, "model", 5]`, `[{"model":""}, "model", 5]`, "11aa40d14e6b60c3", "b60c3"},
	{"escaped contents of model string are removed wholesale", `{"model":"a\"b\\c"}`, `{"model":""}`, "", ""},
	{"duplicate model keys both emptied", `{"model":"first","model":"second"}`, `{"model":"","model":""}`, "", ""},
	{"single excluded member at end drops preceding comma", `{"a":1,"max_tokens":1}`, `{"a":1}`, "", ""},
	{"only excluded member", `{"max_tokens":1}`, `{}`, "", ""},
	{"excluded run at beginning with follower", `{"fallbacks":1,"max_tokens":2,"a":3}`, `{"a":3}`, "", ""},
	{"all members excluded", `{"max_tokens":1,"fallbacks":2}`, `{}`, "", ""},
	{"empty model string stays empty", `{"model":"", "x":1}`, `{"model":"", "x":1}`, "", ""},
	{"escaped string that looks like cch", `{"a": "\\u0063ch=x", "model": "m"}`, `{"a": "\\u0063ch=x", "model": ""}`, "", ""},
	{"run of required tokens at end leaves comma", `{"a":1,"b":2,"fallbacks":3,"fallback_credit_token":4,"max_tokens":5}`, `{"a":1,"b":2,}`, "", ""},
	{"leading and trailing whitespace preserved", "  {\"model\":\"x\"}  ", "  {\"model\":\"\"}  ", "", ""},
	{"nested arrays and objects", `[{"model":"a"},[{"model":"b","fallbacks":[1,{"model":"c"}]}]]`, `[{"model":""},[{"model":""}]]`, "", ""},
	{"excluded member subtree is not collected", `{"max_tokens":{"model":"keep"},"model":"clear"}`, `{"model":""}`, "", ""},
	{"non-string model untouched", `{"model":123,"x":1}`, `{"model":123,"x":1}`, "", ""},
	{"unicode-escaped key is not the model key", `{"m\u006fdel":"x"}`, `{"m\u006fdel":"x"}`, "", ""},
	{"unicode-escaped excluded key is not excluded", `{"max_token\u0073":1,"model":"y"}`, `{"max_token\u0073":1,"model":""}`, "", ""},
	{"whitespace and newlines preserved around edits", "{\"model\":\n\"spaced\",\n\t\"max_tokens\"\t:\t9\n}", "{\"model\":\n\"\"\n}", "", ""},
	{"four backslashes then closing quote", `{"s":"\\\\\\\\","model":"z"}`, `{"s":"\\\\\\\\","model":""}`, "", ""},
	{"fallback_credit_token alone at end", `{"a":1,"fallback_credit_token":6}`, `{"a":1}`, "", ""},
	{"model string then numeric model", `{"model":"x","model":2}`, `{"model":"","model":2}`, "", ""},
	{"deeply nested model emptied", `{"nested":{"a":{"b":{"model":"deep"}}}}`, `{"nested":{"a":{"b":{"model":""}}}}`, "", ""},
	{"value mentioning model untouched", `{"model":"x","y":"model"}`, `{"model":"","y":"model"}`, "", ""},
	{"spaced model value", `{"model": "x" , "y":"model"}`, `{"model": "" , "y":"model"}`, "", ""},
	{"excluded tail after excluded", `{"a":1,"fallbacks":2,"max_tokens":4}`, `{"a":1,}`, "", ""},
}

func TestNormalizeCCHInputVectors(t *testing.T) {
	for _, tc := range normVectors {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeCCHInput([]byte(tc.in))
			if err != nil {
				t.Fatalf("NormalizeCCHInput(%q) error: %v", tc.in, err)
			}
			if string(got) != tc.out {
				t.Fatalf("NormalizeCCHInput(%q)\n got: %q\nwant: %q", tc.in, got, tc.out)
			}
			h := xxhash.NewWithSeed(CCHSeed)
			_, _ = h.Write(got)
			if sum := h.Sum64(); tc.hash != "" && sprintfHex(sum) != tc.hash {
				t.Errorf("xxh64(norm) = %016x, want %s", sum, tc.hash)
			}
			if tc.want != "" {
				if v := sprintfFiveHex(got); v != tc.want {
					t.Errorf("cch(norm) = %s, want %s", v, tc.want)
				}
			}
			// The input slice must not be modified.
			if string([]byte(tc.in)) != tc.in {
				t.Fatalf("input mutated")
			}
		})
	}
}

func sprintfHex(v uint64) string {
	const digits = "0123456789abcdef"
	var b [16]byte
	for i := 15; i >= 0; i-- {
		b[i] = digits[v&0xF]
		v >>= 4
	}
	return string(b[:])
}

func sprintfFive(norm []byte) uint64 {
	h := xxhash.NewWithSeed(CCHSeed)
	_, _ = h.Write(norm)
	return h.Sum64() & 0xFFFFF
}

func sprintfFiveHex(norm []byte) string {
	digits := "0123456789abcdef"
	v := sprintfFive(norm)
	var b [5]byte
	for i := 4; i >= 0; i-- {
		b[i] = digits[v&0xF]
		v >>= 4
	}
	return string(b[:])
}

func TestNormalizeCCHInputErrors(t *testing.T) {
	bad := []string{
		``,
		`   `,
		`{"a":1`,
		`{"a":1}{"b":2}`,
		`{"a":1,}`,
		`"abc`,
		`{"a":}`,
		"{\"a\":\"\\",
		`{"a" 1}`,
		`[1,2`,
		`{"a":1 "b":2}`,
	}
	for _, in := range bad {
		if out, err := NormalizeCCHInput([]byte(in)); err == nil {
			t.Errorf("NormalizeCCHInput(%q) = %q, nil; want error", in, out)
		}
	}
}

func TestNormalizeDoesNotMutateInput(t *testing.T) {
	in := []byte(`{"model":"keep-me-not","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`)
	orig := append([]byte(nil), in...)
	out, err := NormalizeCCHInput(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(in, orig) {
		t.Fatalf("input mutated: %q", in)
	}
	if !bytes.Contains(out, []byte(`"model":""`)) {
		t.Fatalf("output did not clear model: %q", out)
	}
}

// normalizeVectorBody wraps a JSON request with a billing header carrying cch
// "abcde" so that RecomputeCCH zeroes it in place before normalizing.
func normalizeVectorBody(rest string) []byte {
	text := "x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=abcde;"
	tok, _ := json.Marshal(text)
	return []byte(`{"system":[{"type":"text","text":` + string(tok) + `}],` + rest + `}`)
}

// TestRecomputeCCHZeroOnlyCCHByte ensures the zeroing step replaces exactly
// the five cch bytes inside the billing text token and touches nothing else,
// even when the digits "abcde" appear elsewhere in the body.
func TestRecomputeCCHZeroOnlyCCHByte(t *testing.T) {
	body := normalizeVectorBody(`"model":"m","messages":[{"role":"user","content":"abcde cch=abcde"}],"max_tokens":9`)
	// Build the expected zeroed copy by string surgery on the known token.
	text := "x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;"
	tok, _ := json.Marshal(text)
	expectedUnsigned := []byte(`{"system":[{"type":"text","text":` + string(tok) + `}],"model":"m","messages":[{"role":"user","content":"abcde cch=abcde"}],"max_tokens":9}`)
	norm, err := NormalizeCCHInput(expectedUnsigned)
	if err != nil {
		t.Fatal(err)
	}
	want, ok := RecomputeCCH(body)
	if !ok {
		t.Fatalf("RecomputeCCH ok = false")
	}
	if got := sprintfFiveHex(norm); got != want {
		t.Errorf("RecomputeCCH = %q, want %q (xxh64 over zeroed+normalized bytes)", want, got)
	}
	if want == "abcde" {
		t.Errorf("RecomputeCCH returned the placeholder cch unchanged")
	}
}

func TestVerifyCCHSynthetic(t *testing.T) {
	// Build a body whose cch is correct by computing it first, then swap the
	// placeholder in the body for the computed value.
	probe := normalizeVectorBody(`"model":"m","messages":[{"role":"user","content":"hello world"}]`)
	want, ok := RecomputeCCH(probe)
	if !ok {
		t.Fatalf("RecomputeCCH(probe) ok=false")
	}
	good := bytes.Replace(probe, []byte("cch=abcde;"), []byte("cch="+want+";"), 1)
	got, w, ok := VerifyCCH(good)
	if !ok || got != want || w != want {
		t.Errorf("VerifyCCH(good) = (%q, %q, %v), want (%q, %q, true)", got, w, ok, want, want)
	}
	// Tamper with a user message: cch must no longer match.
	tampered := bytes.Replace(good, []byte("hello world"), []byte("hello worlD"), 1)
	if got, w, ok := VerifyCCH(tampered); ok || got == w || got != want {
		t.Errorf("VerifyCCH(tampered) = (%q, %q, %v), want got=%q, want!=got, ok=false", got, w, ok, want)
	}
	// Removing max_tokens must not change the hash (it is excluded).
	noMax := bytes.Replace(good, []byte(`,"max_tokens":9`), nil, 1)
	if good, want, ok := VerifyCCH(noMax); !ok {
		t.Errorf("VerifyCCH(without max_tokens) = (%q, %q, %v), want match", good, want, ok)
	}
}

func TestVerifyFP3Vectors(t *testing.T) {
	// Expected values were computed with experiments/cc353-static/verify_cc_version.py.
	cases := []struct {
		text, semver, picks, fp3 string
	}{
		{"0123456789abcdefghijklmnopqrstuvwxyz", "2.1.353", "47k", "b33"},
		{"0123456789abcdefghijklmnopqrstuvwxyz", "2.1.354", "47k", "a60"},
		{"abc", "2.1.353", "000", "05d"},
		{"abc", "2.1.354", "000", "023"},
		{"ab😀cdefghijklmnop", "2.1.353", "cf0", "7e3"},
		{"ab😀cdefghijklmnop", "2.1.354", "cf0", "f37"},
		{"汉字测试abcdefghijklmnopqrstuvwxyz", "2.1.353", "adq", "e78"},
		{"abcdéfghijklmnopqrstuvwxyz", "2.1.353", "éhu", "79e"},
		{"x-anthropic-billing-header: cc_version=2.1.353.05d;", "2.1.353", "toh", "e30"},
		{"", "2.1.353", "000", "05d"},
	}
	for _, tc := range cases {
		got, picks := fp3Of(tc.text, tc.semver)
		if picks != tc.picks {
			t.Errorf("fp3Of(%q, %s) picks = %q, want %q", tc.text, tc.semver, picks, tc.picks)
		}
		if got != tc.fp3 {
			t.Errorf("fp3Of(%q, %s) = %q, want %q", tc.text, tc.semver, got, tc.fp3)
		}
	}
}

func TestVerifyFP3CandidateSelection(t *testing.T) {
	// Under 2.1.353, "abc" and "" both hash to fp3 "05d".
	billing := BillingFields{Version: "2.1.353.05d", Semver: "2.1.353"}
	mkBody := func(messages string) []byte {
		return []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;"}],"messages":` + messages + `}`)
	}

	// String content of a user message.
	got, want, ok := VerifyFP3(mkBody(`[{"role":"user","content":"abc"}]`), billing)
	if !ok || got != "05d" || want != "05d" {
		t.Errorf("string content: VerifyFP3 = (%q, %q, %v), want (05d, 05d, true)", got, want, ok)
	}
	// Array content: the matching text block is not the first candidate; the
	// image block and the assistant message must be skipped.
	got, want, ok = VerifyFP3(mkBody(`[
		{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"text","text":"hello world"},{"type":"text","text":"abc"}]},
		{"role":"assistant","content":"zzz"},
		{"role":"user","content":[{"type":"tool_result","content":"abc"},{"type":"text","text":"zzz"}]}
	]`), billing)
	if !ok || got != "05d" || want != "05d" {
		t.Errorf("array content: VerifyFP3 = (%q, %q, %v), want (05d, 05d, true)", got, want, ok)
	}
	// A text block with no text field counts as an empty candidate (fp3 05d).
	got, want, ok = VerifyFP3(mkBody(`[{"role":"user","content":[{"type":"text"}]}]`), billing)
	if !ok || got != "05d" || want != "05d" {
		t.Errorf("text block without text: VerifyFP3 = (%q, %q, %v), want (05d, 05d, true)", got, want, ok)
	}
	// Mismatch: observed suffix 05d but the only candidate "hello world"
	// computes to "140" under 2.1.353. (Short strings like "zzz" hash to 05d
	// because the picks fall back to "000", so they cannot serve as a miss.)
	got, want, ok = VerifyFP3(mkBody(`[{"role":"user","content":"hello world"}]`), billing)
	if ok {
		t.Errorf("mismatch: VerifyFP3 = (%q, %q, %v), want ok=false", got, want, ok)
	}
	if got != "05d" || want != "140" {
		t.Errorf("mismatch: VerifyFP3 = (%q, %q), want got=05d want=140", got, want)
	}
	if want != fp3String("hello world", "2.1.353") {
		t.Errorf("mismatch: want = %q, want fp3 of first candidate %q", want, fp3String("hello world", "2.1.353"))
	}
	// No user candidates at all.
	got, want, ok = VerifyFP3(mkBody(`[{"role":"assistant","content":"abc"}]`), billing)
	if ok || want != "" || got != "05d" {
		t.Errorf("no candidates: VerifyFP3 = (%q, %q, %v), want (05d, \"\", false)", got, want, ok)
	}
	// Synthetic wrapper: candidates are tried normally, plus ""; here the
	// wrapped text does not hash to 05d but "" does, and "" is only added when
	// some candidate starts with the exact prefix.
	wrapped := syntheticUserPrefix + "abc"
	got, want, ok = VerifyFP3(mkBody(`[{"role":"user","content":`+jsonString(wrapped)+`}]`), billing)
	if !ok || got != "05d" || want != "05d" {
		t.Errorf("synthetic wrapper: VerifyFP3 = (%q, %q, %v), want (05d, 05d, true)", got, want, ok)
	}
	// The same wrapped text with the prefix altered by one character does not
	// get the empty candidate, so it must not match.
	almost := syntheticUserPrefix[:len(syntheticUserPrefix)-1] + " " + "abc"
	got, want, ok = VerifyFP3(mkBody(`[{"role":"user","content":`+jsonString(almost)+`}]`), billing)
	if ok {
		t.Errorf("near-miss prefix: VerifyFP3 = (%q, %q, %v), want ok=false", got, want, ok)
	}
	// Version with no fourth segment: observed suffix is "" and nothing matches.
	got, want, ok = VerifyFP3(mkBody(`[{"role":"user","content":"abc"}]`), BillingFields{Version: "2.1.353", Semver: "2.1.353"})
	if ok || got != "" {
		t.Errorf("no suffix: VerifyFP3 = (%q, %q, %v), want (\"\", _, false)", got, want, ok)
	}
}

func fp3String(text, semver string) string {
	v, _ := fp3Of(text, semver)
	return v
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestParseBillingEdgeCases(t *testing.T) {
	// No billing line.
	if _, ok := ParseBillingFromBody([]byte(`{"system":[{"type":"text","text":"hello"}]}`)); ok {
		t.Errorf("no billing header: ok = true")
	}
	// No system at all.
	if _, ok := ParseBillingFromBody([]byte(`{"messages":[]}`)); ok {
		t.Errorf("no system: ok = true")
	}
	// Invalid JSON.
	if _, ok := ParseBillingFromBody([]byte(`{"system":`)); ok {
		t.Errorf("invalid JSON: ok = true")
	}
	// system as a plain string.
	body := []byte(`{"system":"x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=012ab; cc_prompt_id=p1;"}`)
	bf, ok := ParseBillingFromBody(body)
	if !ok {
		t.Fatalf("string system: ok = false")
	}
	if bf.Version != "2.1.353.05d" || bf.Semver != "2.1.353" || bf.Entrypoint != "cli" || bf.CCH != "012ab" || !bf.HasCCH {
		t.Errorf("string system: unexpected fields %+v", bf)
	}
	// cc_* keys only: cc_version, cc_entrypoint, cc_prompt_id (cch is not a label).
	if bf.Fields["cc_prompt_id"] != "p1" || len(bf.Fields) != 3 {
		t.Errorf("string system: Fields = %v", bf.Fields)
	}
	// Billing block is the second text block.
	body = []byte(`{"system":[{"type":"text","text":"first"},{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.023; cc_entrypoint=sdk-cli;"}]}`)
	bf, ok = ParseBillingFromBody(body)
	if !ok || bf.Version != "2.1.354.023" || bf.Semver != "2.1.354" || bf.HasCCH || bf.CCH != "" {
		t.Errorf("second block: ok=%v fields=%+v", ok, bf)
	}
	// Non-cc_ labels are ignored; whitespace around keys/values/segments is trimmed;
	// segments without '=' are skipped; only the first '=' splits.
	body = []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header:  cc_version = 2.1.353.05d ; cc_entrypoint=cli; foo=bar; cc_prompt_id=a=b; garbage; cc_other=x\nignored second line cc_version=9.9.9;"}]}`)
	bf, ok = ParseBillingFromBody(body)
	if !ok {
		t.Fatalf("messy header: ok = false")
	}
	if bf.Version != "2.1.353.05d" || bf.Entrypoint != "cli" {
		t.Errorf("messy header: Version=%q Entrypoint=%q", bf.Version, bf.Entrypoint)
	}
	if bf.Fields["cc_prompt_id"] != "a=b" {
		t.Errorf("messy header: cc_prompt_id = %q, want a=b", bf.Fields["cc_prompt_id"])
	}
	if _, has := bf.Fields["foo"]; has {
		t.Errorf("messy header: non-cc_ key foo stored")
	}
	if _, has := bf.Fields["garbage"]; has {
		t.Errorf("messy header: garbage stored")
	}
	if strings.Contains(bf.Raw, "\n") {
		t.Errorf("messy header: Raw = %q must be the first line only", bf.Raw)
	}
}

func TestVerifyBodyNoBilling(t *testing.T) {
	r := VerifyBody([]byte(`{"model":"claude-x","messages":[{"role":"user","content":"abc"}]}`))
	if r.HasBilling || r.CCHPresent || r.CCHMatch || r.FP3Match || r.Got != "" || r.Want != "" {
		t.Errorf("unexpected Report for body without billing: %+v", r)
	}
	if !hasReason(r.Reasons, "no billing") {
		t.Errorf("Reasons = %v, want a no-billing explanation", r.Reasons)
	}
	if r := VerifyBody(nil); r.HasBilling {
		t.Errorf("nil body: HasBilling = true")
	}
}

func TestVerifyBodySyntheticValidAndTampered(t *testing.T) {
	// Valid synthetic body built from the same header shape as captures.
	text := "x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;"
	msg := "0123456789abcdefghijklmnopqrstuvwxyz"
	fp := fp3String(msg, "2.1.353")
	if fp != "b33" {
		t.Fatalf("unexpected fp3 = %q", fp)
	}
	text = strings.Replace(text, "05d", fp, 1)
	body := []byte(`{"system":[{"type":"text","text":` + jsonString(text) + `}],"model":"m","max_tokens":16,"messages":[{"role":"user","content":` + jsonString(msg) + `}]}`)
	want, ok := RecomputeCCH(body)
	if !ok {
		t.Fatalf("RecomputeCCH ok=false")
	}
	body = bytes.Replace(body, []byte("cch=00000;"), []byte("cch="+want+";"), 1)
	r := VerifyBody(body)
	if !r.HasBilling || !r.CCHPresent || !r.CCHMatch || !r.FP3Match || len(r.Reasons) != 0 {
		t.Errorf("valid synthetic body: %+v", r)
	}
	if r.Got != want || r.Want != want {
		t.Errorf("Post Got/Want = %q/%q, want %q", r.Got, r.Want, want)
	}

	// Flip one non-excluded byte (user text): cch fails, fp3 still holds.
	bad := bytes.Replace(body, []byte("abcdefghij"), []byte("abcdeFghij"), 1)
	r = VerifyBody(bad)
	if r.CCHMatch || !r.CCHPresent || !r.HasBilling {
		t.Errorf("tampered cch: %+v", r)
	}
	if !hasReason(r.Reasons, "cch mismatch") {
		t.Errorf("tampered cch: Reasons = %v", r.Reasons)
	}
	if r.Got == r.Want {
		t.Errorf("tampered cch: Got == Want == %q", r.Got)
	}

	// Change only an excluded max_tokens value: cch stays valid (excluded).
	excl := bytes.Replace(body, []byte(`"max_tokens":16`), []byte(`"max_tokens":17`), 1)
	r = VerifyBody(excl)
	if !r.CCHMatch {
		t.Errorf("max_tokens change affected cch: %+v", r)
	}

	// Change the model value: cch stays valid (model is emptied before hashing).
	mod := bytes.Replace(body, []byte(`"model":"m"`), []byte(`"model":"other-long-model"`), 1)
	r = VerifyBody(mod)
	if !r.CCHMatch {
		t.Errorf("model change affected cch: %+v", r)
	}

	// Corrupt the fp3 suffix: fp3 fails, cch still valid.
	fpBad := bytes.Replace(body, []byte("."+fp+";"), []byte("."+"000"+";"), 1)
	if bytes.Equal(fpBad, body) {
		// fp might be 000-less already; pick a guaranteed different suffix.
		other := "111"
		if fp == other {
			other = "222"
		}
		fpBad = bytes.Replace(body, []byte("."+fp+";"), []byte("."+other+";"), 1)
	}
	r = VerifyBody(fpBad)
	if r.FP3Match {
		t.Errorf("corrupted fp3 suffix still matched: %+v", r)
	}
	if !hasReason(r.Reasons, "fp3 mismatch") {
		t.Errorf("corrupted fp3: Reasons = %v", r.Reasons)
	}
}

func TestRecomputeCCHLocatesBillingInInnerBlockOnly(t *testing.T) {
	// "cch=abcde" appears in a user message before the billing block in the
	// JSON; the replacement must hit the billing header line, not the message.
	body := []byte(`{"messages":[{"role":"user","content":"cch=abcde cch=11111"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=abcde;"},{"type":"text","text":"second cch=fffff"}]}`)
	want, ok := RecomputeCCH(body)
	if !ok {
		t.Fatalf("RecomputeCCH ok=false")
	}
	// Compute the expected hash independently: zero only the header cch.
	unsigned := []byte(`{"messages":[{"role":"user","content":"cch=abcde cch=11111"}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.05d; cc_entrypoint=cli; cch=00000;"},{"type":"text","text":"second cch=fffff"}]}`)
	norm, err := NormalizeCCHInput(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	if exp := sprintfFiveHex(norm); want != exp {
		t.Errorf("RecomputeCCH = %q, want %q (must zero only the header cch)", want, exp)
	}
}

func TestRecomputeCCHNoCCH(t *testing.T) {
	body := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.353.cc7; cc_entrypoint=sdk-cli;"}]}`)
	if v, ok := RecomputeCCH(body); ok || v != "" {
		t.Errorf("RecomputeCCH(no cch) = (%q, %v), want (\"\", false)", v, ok)
	}
	if g, w, ok := VerifyCCH(body); ok || g != "" || w != "" {
		t.Errorf("VerifyCCH(no cch) = (%q, %q, %v), want (\"\", \"\", false)", g, w, ok)
	}
	// No billing block at all.
	if v, ok := RecomputeCCH([]byte(`{"system":[{"type":"text","text":"hi"}]}`)); ok {
		t.Errorf("RecomputeCCH(no billing) = (%q, %v), want false", v, ok)
	}
	// Invalid JSON.
	if v, ok := RecomputeCCH([]byte(`not json`)); ok {
		t.Errorf("RecomputeCCH(invalid json) = (%q, %v), want false", v, ok)
	}
}

func TestNormalizeMatchesAllFixtureOracleHashes(t *testing.T) {
	// cch_probe.normalize over every fixture (cch zeroed first when present);
	// lengths and sha256 digests were produced by the Python oracle.
	cases := map[string]struct {
		zero bool
		len  int
		sha  string
	}{
		"cc353-mock_raw.bg_005_cli.raw":                         {true, 98631, "b0b5e7efd4829c7f967a1d60e69d49be096f1781a40188fe830a91f5391890c6"},
		"cc353-mock_raw.bg_008_cli.raw":                         {true, 881, "f626d5e6a0460bc6a63f27fc2bf7e779f6f55488eb3ac3c5702e2f5dd6022429"},
		"cc353-mock_raw.disp2_006_sdk-cli-nocch.raw":            {false, 89475, "2f22fef73cecd06b151a818abd69275b28576830ffbb550e66e40fabc6a240d6"},
		"cc353-mock_raw.sdk1_001_sdk-ts.raw":                    {true, 59404, "abdf204a9f301bb392480f2c7b088dbb4980752df6a9c67542fadc8cbd05b498"},
		"cc353-mock_raw.tnt_007_claude-desktop.raw":             {true, 87669, "53b8af2bc894720f1295be1c73acc2d27c75859be051e8e4ad79f66b8e97f689"},
		"cc353-mock_raw.tnt_008_claude-vscode.raw":              {true, 87834, "666dd8c93825d929aa1945cf6fd2b62850f0cce61f2ad1c655f848e8964110a8"},
		"cc353-telemetry_raw.disp353_046_claude-desktop-3p.raw": {true, 20879, "fce4d3299ad1b47b7eef1a51e48a2ec2c8fefba2d9349ebfba5839368d1a0199"},
		"cc353-telemetry_raw.disp353_055_claude-desktop-3p.raw": {true, 148438, "fb06da6eabc7dd180e3efd59d7453d357529cd6853d5e40321de1ec4fc6d4443"},
		"cc353-telemetry_raw.envm_012_sdk-cli-workload.raw":     {true, 87896, "1bd0f4cf137911b4415179b6365780f54525a34837518ee220fb0fbc3ace1260"},
		"cc353-telemetry_raw.sdkvc1_005_sdk-ts.raw":             {true, 4116, "8ee222aa4d544d754162a24c1bd01d05104455ad87ebb683c3398870e1ac42fa"},
		"cc353-telemetry_raw.sp1_031_sdk-cli.raw":               {true, 915, "731454fdeab7b484945ca31d15251131d70deb6fa6d6562dec58751ff543eeb7"},
		"cc353-telemetry_raw.tags1_020_sdk-cli-nocch.raw":       {false, 88048, "db8a79f84dcd1c203ea2a54cac2e8b138096a74630b574911381ebf0010e3f42"},
	}
	for _, tc := range fixtureCases {
		exp, ok := cases[tc.file]
		if !ok {
			t.Fatalf("no oracle for %s", tc.file)
		}
		body := readFixture(t, tc.file)
		if exp.zero {
			billing, _ := ParseBillingFromBody(body)
			if _, ok := locateOff(t, body, billing); !ok {
				t.Fatalf("%s: cch offset not located", tc.file)
			}
			body = zeroCCH(t, body)
		}
		norm, err := NormalizeCCHInput(body)
		if err != nil {
			t.Errorf("%s: NormalizeCCHInput: %v", tc.file, err)
			continue
		}
		if len(norm) != exp.len {
			t.Errorf("%s: normalized len = %d, want %d", tc.file, len(norm), exp.len)
		}
		sum := sha256.Sum256(norm)
		if got := hex.EncodeToString(sum[:]); got != exp.sha {
			t.Errorf("%s: normalized sha256 = %s, want %s", tc.file, got, exp.sha)
		}
	}
}

// locateOff finds the raw cch digits offset for the billing line (test helper).
func locateOff(t *testing.T, body []byte, billing BillingFields) (int, bool) {
	t.Helper()
	text, ok := firstBillingText(body)
	if !ok {
		return 0, false
	}
	decOff, ok := cchDecodedOffset(firstLineOf(text))
	if !ok {
		return 0, false
	}
	return cchDigitsRawOffset(body, text, decOff)
}

// zeroCCH returns a copy of body with the five cch digits replaced by "00000".
func zeroCCH(t *testing.T, body []byte) []byte {
	t.Helper()
	billing, _ := ParseBillingFromBody(body)
	off, ok := locateOff(t, body, billing)
	if !ok {
		t.Fatalf("zeroCCH: offset not found")
	}
	out := append([]byte(nil), body...)
	copy(out[off:off+5], "00000")
	return out
}

func TestDecodeEscapeLen(t *testing.T) {
	cases := []struct {
		in              string
		decoded, rawLen int
		ok              bool
	}{
		{`\"`, 1, 2, true},
		{`\\`, 1, 2, true},
		{`\n`, 1, 2, true},
		{`\u0041`, 1, 6, true},
		{`\u00e9`, 2, 6, true},
		{`\u4e2d`, 3, 6, true},
		{`\ud83d\ude00`, 4, 12, true},
		{`\ud83dx`, 3, 6, true}, // lone high surrogate -> U+FFFD
		{`\udc00`, 3, 6, true},
		{`\uZZZZ`, 0, 0, false},
		{`\u12`, 0, 0, false},
		{`x`, 0, 0, false},
	}
	for _, tc := range cases {
		d, r, ok := decodeEscapeLen([]byte(tc.in))
		if d != tc.decoded || r != tc.rawLen || ok != tc.ok {
			t.Errorf("decodeEscapeLen(%q) = (%d, %d, %v), want (%d, %d, %v)", tc.in, d, r, ok, tc.decoded, tc.rawLen, tc.ok)
		}
	}
}

// TestAgainstAllCaptures sweeps every raw capture matched by the
// CC_WIRE_CAPTURE_GLOB environment variable and prints one JSON line with the
// verify_billing_fields.py convention: total = bodies with a billing header
// line, cch_present = billing lines carrying cch=, cch_match = observed cch
// equals the recomputed cch, mismatch = cch present but wrong or not
// recomputable. It skips when the variable is empty.
func TestAgainstAllCaptures(t *testing.T) {
	pattern := os.Getenv("CC_WIRE_CAPTURE_GLOB")
	if pattern == "" {
		t.Skip("CC_WIRE_CAPTURE_GLOB not set")
	}
	files, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob %q: %v", pattern, err)
	}
	sort.Strings(files)

	var total, cchPresent, cchMatch, mismatch, noBilling, unreadable int
	var badFiles []string
	entrypoints := map[string]int{}
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			unreadable++
			continue
		}
		billing, ok := ParseBillingFromBody(body)
		if !ok {
			noBilling++
			continue
		}
		total++
		entrypoints[billing.Entrypoint]++
		if !billing.HasCCH {
			continue
		}
		cchPresent++
		got, want, ok := VerifyCCH(body)
		if ok && got == want {
			cchMatch++
			continue
		}
		mismatch++
		badFiles = append(badFiles, f+" got="+got+" want="+want)
	}
	sort.Strings(badFiles)
	summary := struct {
		Files       int            `json:"files"`
		Total       int            `json:"total"`
		CCHPresent  int            `json:"cch_present"`
		CCHMatch    int            `json:"cch_match"`
		Mismatch    int            `json:"mismatch"`
		NoBilling   int            `json:"no_billing"`
		Unreadable  int            `json:"unreadable"`
		Entrypoints map[string]int `json:"entrypoints"`
		Bad         []string       `json:"bad"`
	}{
		Files:       len(files),
		Total:       total,
		CCHPresent:  cchPresent,
		CCHMatch:    cchMatch,
		Mismatch:    mismatch,
		NoBilling:   noBilling,
		Unreadable:  unreadable,
		Entrypoints: entrypoints,
		Bad:         badFiles,
	}
	line, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	t.Logf("%s", line)
	if total == 0 {
		t.Fatalf("no capture with a billing header matched %q (files=%d)", pattern, len(files))
	}
	if mismatch != 0 {
		t.Errorf("cch mismatch on %d capture(s): %v", mismatch, badFiles)
	}
}

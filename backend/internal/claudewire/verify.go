package claudewire

import "fmt"

// Report is the summary of VerifyBody for one /v1/messages request body.
type Report struct {
	HasBilling bool     // a billing header line was found in system blocks
	CCHPresent bool     // the billing line carries cch=
	CCHMatch   bool     // observed cch equals the recomputed cch
	FP3Match   bool     // observed cc_version fp3 suffix matches a user-text candidate
	Got        string   // observed cch
	Want       string   // recomputed cch
	Reasons    []string // human-readable findings; empty when every applicable check passed
}

// VerifyBody runs the full wire check on a /v1/messages request body:
//
//   - locate the billing header line in the system blocks;
//   - when cch= is present, zero its five bytes in a private copy, normalize
//     and recompute the xxh64 checksum (VerifyCCH);
//   - recompute fp3 from the user message texts and compare with the observed
//     cc_version suffix (VerifyFP3).
//
// A missing billing line or a missing cch is not an error; it is reported via
// HasBilling / CCHPresent and explained in Reasons. Got/Want always carry the
// cch values (empty when not applicable).
func VerifyBody(body []byte) Report {
	var r Report
	billing, found := ParseBillingFromBody(body)
	r.HasBilling = found
	if !found {
		r.Reasons = append(r.Reasons, "no billing header line in system blocks")
		return r
	}
	r.CCHPresent = billing.HasCCH
	if billing.HasCCH {
		got, want, recomputed := VerifyCCH(body)
		r.Got, r.Want = got, want
		switch {
		case !recomputed && want == "":
			r.Reasons = append(r.Reasons, fmt.Sprintf("cch not recomputable (got=%s)", got))
		case got == want:
			r.CCHMatch = true
		default:
			r.Reasons = append(r.Reasons, fmt.Sprintf("cch mismatch: got=%s want=%s", got, want))
		}
	} else {
		r.Reasons = append(r.Reasons, "no cch in billing header")
	}

	if billing.Version == "" {
		r.Reasons = append(r.Reasons, "billing header has no cc_version")
		return r
	}
	if versionSuffix(billing.Version) == "" {
		r.Reasons = append(r.Reasons, fmt.Sprintf("cc_version %q has no 3-hex fp3 suffix", billing.Version))
		return r
	}
	fpGot, fpWant, fpOK := VerifyFP3(body, billing)
	if fpOK {
		r.FP3Match = true
	} else {
		r.Reasons = append(r.Reasons, fmt.Sprintf("fp3 mismatch: got=%s want=%s", fpGot, fpWant))
	}
	return r
}

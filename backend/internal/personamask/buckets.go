package personamask

import (
	"encoding/json"
	"strings"
)

// HidePlan carries two ways to describe how many injected tokens to hide:
//
//   - HideTokens (legacy single total): deducted uncached input first, then
//     cache creation, then cache read.
//   - InputHide / CacheHide / CachedPrefix (bucket mode, mirrors vm2api
//     boxHideTokens + hidePersonaUsage): injected tokens that were sent
//     uncached are taken from input_tokens (unless the outbound prompt carried a
//     later cache breakpoint and the injected prefix was billed in the cache
//     buckets, in which case CachedPrefix moves them to the cache deduction);
//     injected tokens known to sit in the cached prefix are taken from the cache
//     buckets only and never spill into the caller's uncached tail.
//
// The behaviour of the legacy fields is unchanged. Bucket mode is selected
// whenever any of InputHide / CacheHide / CachedPrefix is set.

// deductCacheTokensMap subtracts cacheHide from the cache buckets (read first,
// then creation; nested creation split honours cacheTtl "5m" vs default "1h"),
// mirroring vm2api deductCacheTokens. It returns the number of tokens it could
// not deduct.
func deductCacheTokensMap(out map[string]any, cacheHide int, cacheTtl string) int {
	rem := cacheHide
	readKey := ""
	if _, ok := out["cache_read_input_tokens"]; ok {
		readKey = "cache_read_input_tokens"
	} else if _, ok := out["cache_read_tokens"]; ok {
		readKey = "cache_read_tokens"
	}
	if rem > 0 && readKey != "" && nonNeg(usageInt(out[readKey])) > 0 {
		cur := nonNeg(usageInt(out[readKey]))
		takeRead := min(cur, rem)
		out[readKey] = cur - takeRead
		if readKey == "cache_read_input_tokens" {
			if v, ok := out["cache_read_tokens"]; ok {
				out["cache_read_tokens"] = nonNeg(nonNeg(usageInt(v)) - takeRead)
			}
		}
		for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
			if d, ok := out[k].(map[string]any); ok {
				if _, ok := d["cached_tokens"]; ok {
					d["cached_tokens"] = nonNeg(nonNeg(usageInt(d["cached_tokens"])) - takeRead)
				}
			}
		}
		rem -= takeRead
	}

	createKey := ""
	if _, ok := out["cache_creation_input_tokens"]; ok {
		createKey = "cache_creation_input_tokens"
	} else if _, ok := out["cache_creation_tokens"]; ok {
		createKey = "cache_creation_tokens"
	}
	if rem > 0 && createKey != "" && nonNeg(usageInt(out[createKey])) > 0 {
		cur := nonNeg(usageInt(out[createKey]))
		takeCreate := min(cur, rem)
		out[createKey] = cur - takeCreate
		if createKey == "cache_creation_input_tokens" {
			if v, ok := out["cache_creation_tokens"]; ok {
				out["cache_creation_tokens"] = nonNeg(nonNeg(usageInt(v)) - takeCreate)
			}
		}
		if cc, ok := out["cache_creation"].(map[string]any); ok {
			splitRem := takeCreate
			keys := []string{"ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens"}
			if cacheTtl == "5m" {
				keys = []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"}
			}
			for _, k := range keys {
				if splitRem <= 0 {
					break
				}
				v, ok := cc[k]
				if !ok {
					continue
				}
				n := nonNeg(usageInt(v))
				if n <= 0 {
					continue
				}
				take := min(n, splitRem)
				cc[k] = n - take
				splitRem -= take
			}
		}
		if d, ok := out["prompt_tokens_details"].(map[string]any); ok {
			if _, ok := d["cache_creation_tokens"]; ok {
				d["cache_creation_tokens"] = nonNeg(nonNeg(usageInt(d["cache_creation_tokens"])) - takeCreate)
			}
		}
		if d, ok := out["input_tokens_details"].(map[string]any); ok {
			if _, ok := d["cache_write_tokens"]; ok {
				d["cache_write_tokens"] = nonNeg(nonNeg(usageInt(d["cache_write_tokens"])) - takeCreate)
			}
		}
		rem -= takeCreate
	}
	return rem
}

// deductUsageBucket mirrors vm2api hidePersonaUsage (crs-persona-usage.mjs).
func deductUsageBucket(usage map[string]any, plan HidePlan, cacheTtl string) int {
	if usage == nil {
		return 0
	}
	inputKey := ""
	if _, ok := usage["input_tokens"]; ok {
		inputKey = "input_tokens"
	} else if _, ok := usage["prompt_tokens"]; ok {
		inputKey = "prompt_tokens"
	}
	curInput := 0
	if inputKey != "" {
		curInput = nonNeg(usageInt(usage[inputKey]))
	}
	cacheRead := nonNeg(usageInt(usage["cache_read_input_tokens"]))
	if cacheRead == 0 {
		cacheRead = nonNeg(usageInt(usage["cache_read_tokens"]))
	}
	cacheCreate := nonNeg(usageInt(usage["cache_creation_input_tokens"]))
	if _, ok := usage["cache_creation_input_tokens"]; !ok {
		cacheCreate = nonNeg(usageInt(usage["cache_creation_tokens"]))
	}
	if cacheCreate == 0 {
		if cc, ok := usage["cache_creation"].(map[string]any); ok {
			cacheCreate = nonNeg(usageInt(cc["ephemeral_5m_input_tokens"])) +
				nonNeg(usageInt(cc["ephemeral_1h_input_tokens"]))
		}
	}
	hasUpstreamCache := cacheRead > 0 || cacheCreate > 0

	visibleInput := curInput + cacheRead + cacheCreate
	floorTotal := 0
	if plan.MinInputTokens > 0 {
		floorTotal = min(visibleInput, plan.MinInputTokens)
	}
	budget := visibleInput - floorTotal
	if budget < 0 {
		budget = 0
	}
	rest := budget
	before := curInput + cacheRead + cacheCreate

	totalInputHide := plan.InputHide
	if totalInputHide < 0 {
		totalInputHide = 0
	}
	totalCacheHide := 0
	if plan.CacheHide > 0 {
		totalCacheHide = plan.CacheHide
	}
	if hasUpstreamCache {
		if plan.CachedPrefix && totalInputHide > curInput {
			totalCacheHide += totalInputHide
			totalInputHide = 0
		}
	} else if totalCacheHide > 0 {
		totalInputHide += totalCacheHide
		totalCacheHide = 0
	}

	if totalCacheHide > 0 {
		take := min(rest, totalCacheHide)
		if take > 0 {
			leftover := deductCacheTokensMap(usage, take, cacheTtl)
			rest -= take - leftover
		}
	}
	if totalInputHide > 0 {
		cur := curInput
		if inputKey != "" {
			cur = nonNeg(usageInt(usage[inputKey]))
		}
		take := min(cur, rest, totalInputHide)
		if take > 0 && inputKey != "" {
			usage[inputKey] = cur - take
			if inputKey == "input_tokens" {
				if v, ok := usage["prompt_tokens"]; ok {
					p := nonNeg(usageInt(v)) - take
					if p < cur-take {
						p = cur - take
					}
					usage["prompt_tokens"] = p
				}
			}
		}
	}

	RecomputeTotalTokens(usage)

	// Reported deduction = how much cache/input the visible counters shrank.
	after := 0
	if inputKey != "" {
		after += nonNeg(usageInt(usage[inputKey]))
	}
	after += nonNeg(usageInt(usage["cache_read_input_tokens"]))
	if _, ok := usage["cache_creation_input_tokens"]; ok {
		after += nonNeg(usageInt(usage["cache_creation_input_tokens"]))
	} else {
		after += nonNeg(usageInt(usage["cache_creation_tokens"]))
		if cc, ok := usage["cache_creation"].(map[string]any); ok {
			after += nonNeg(usageInt(cc["ephemeral_5m_input_tokens"])) + nonNeg(usageInt(cc["ephemeral_1h_input_tokens"]))
		}
	}
	if d := before - after; d > 0 {
		return d
	}
	return 0
}

// BoxHide computes a bucket-mode HidePlan the way vm2api boxHideTokens does.
// inputHide = uncached + overlay + tools. cacheHide is the portion of the
// injected blocks billed in the cached prefix. cachedPrefix mirrors vm2api's
// usage_passthrough_presets behaviour (true on the CRAG path).
func BoxHide(uncached, cacheHide, overlay, tools, minInputTokens int, cachedPrefix bool) HidePlan {
	inputHide := uncached + overlay + tools
	return HidePlan{
		InputHide:      inputHide,
		CacheHide:      cacheHide,
		CachedPrefix:   cachedPrefix,
		MinInputTokens: minInputTokens,
	}
}

// ApplyPlanToMap deducts using the bucket algorithm when bucket fields are set,
// otherwise falls back to the legacy DeductUsageMap path. It is exported for
// callers (service layer) that hold decoded usage maps.
func ApplyPlanToMap(usage map[string]any, plan HidePlan) int {
	if usage == nil {
		return 0
	}
	if plan.InputHide > 0 || plan.CacheHide > 0 || plan.CachedPrefix {
		return deductUsageBucket(usage, plan, "1h")
	}
	return DeductUsageMap(usage, plan)
}

// HideUsageInBody decodes an Anthropic message body, deducts the plan from the
// top-level "usage" and the nested "message"."usage" objects, and re-encodes it.
// Unparseable input is returned unchanged.
func HideUsageInBody(body []byte, plan HidePlan) []byte {
	if len(body) == 0 {
		return body
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return body
	}
	changed := false
	if u, ok := obj["usage"].(map[string]any); ok {
		ApplyPlanToMap(u, plan)
		changed = true
	}
	if msg, ok := obj["message"].(map[string]any); ok {
		if u, ok := msg["usage"].(map[string]any); ok {
			ApplyPlanToMap(u, plan)
			changed = true
		}
	}
	if !changed {
		return body
	}
	out, err := encodeJSON(obj)
	if err != nil {
		return body
	}
	return out
}

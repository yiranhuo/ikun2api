package service

import "testing"

// TestRiskControlDefaultsDisableVolumeLimits verifies that the tier-2 volume
// limits (RPM / concurrency / duplicate flood) are opt-in: the shipped default
// policy must not throttle normal users, and an explicit 0 must survive
// Normalize so an operator can always turn them off.
func TestRiskControlDefaultsDisableVolumeLimits(t *testing.T) {
	def := DefaultRiskControlConfig()
	if def.MaxRPM != 0 || def.MaxConcurrency != 0 || def.DuplicateMaxRepeats != 0 {
		t.Fatalf("default volume limits must be disabled (0), got rpm=%d conc=%d dup=%d", def.MaxRPM, def.MaxConcurrency, def.DuplicateMaxRepeats)
	}
	cfg := DefaultRiskControlConfig()
	cfg.Enabled = true
	cfg.ShadowMode = false
	cfg.Normalize()
	if cfg.MaxRPM != 0 || cfg.MaxConcurrency != 0 || cfg.DuplicateMaxRepeats != 0 {
		t.Fatalf("normalize must keep 0 as disabled, got rpm=%d conc=%d dup=%d", cfg.MaxRPM, cfg.MaxConcurrency, cfg.DuplicateMaxRepeats)
	}
	// Negative values clamp to 0 (disabled), never to the old non-zero defaults.
	neg := DefaultRiskControlConfig()
	neg.MaxRPM = -1
	neg.MaxConcurrency = -2
	neg.DuplicateMaxRepeats = -3
	neg.Normalize()
	if neg.MaxRPM != 0 || neg.MaxConcurrency != 0 || neg.DuplicateMaxRepeats != 0 {
		t.Fatalf("negative volume limits must clamp to 0, got rpm=%d conc=%d dup=%d", neg.MaxRPM, neg.MaxConcurrency, neg.DuplicateMaxRepeats)
	}
	// An operator opting in still works.
	opt := DefaultRiskControlConfig()
	opt.MaxRPM = 30
	opt.MaxConcurrency = 4
	opt.DuplicateMaxRepeats = 3
	opt.Normalize()
	if opt.MaxRPM != 30 || opt.MaxConcurrency != 4 || opt.DuplicateMaxRepeats != 3 {
		t.Fatalf("explicit limits must be kept, got rpm=%d conc=%d dup=%d", opt.MaxRPM, opt.MaxConcurrency, opt.DuplicateMaxRepeats)
	}
}

// TestRiskControlStoredZeroLimitsSurviveMerge verifies that a stored policy
// with explicit 0 limits (an operator turning them off) is not overwritten by
// non-zero defaults on load.
func TestRiskControlStoredZeroLimitsSurviveMerge(t *testing.T) {
	stored := DefaultRiskControlConfig()
	stored.Enabled = true
	stored.ShadowMode = false
	stored.MaxRPM = 0
	stored.MaxConcurrency = 0
	stored.DuplicateMaxRepeats = 0
	merged := mergeRiskConfig(DefaultRiskControlConfig(), stored)
	if merged.MaxRPM != 0 || merged.MaxConcurrency != 0 || merged.DuplicateMaxRepeats != 0 {
		t.Fatalf("stored 0 limits must survive merge, got rpm=%d conc=%d dup=%d", merged.MaxRPM, merged.MaxConcurrency, merged.DuplicateMaxRepeats)
	}
	stored.MaxRPM = 45
	stored.MaxConcurrency = 7
	stored.DuplicateMaxRepeats = 9
	merged = mergeRiskConfig(DefaultRiskControlConfig(), stored)
	if merged.MaxRPM != 45 || merged.MaxConcurrency != 7 || merged.DuplicateMaxRepeats != 9 {
		t.Fatalf("stored explicit limits must survive merge, got rpm=%d conc=%d dup=%d", merged.MaxRPM, merged.MaxConcurrency, merged.DuplicateMaxRepeats)
	}
}

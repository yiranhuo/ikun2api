package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// SettingKeySlotKernelCanary persists the mimic-template canary state:
// {"candidate":"<blocks json>","percent":5,"tripped":false,...}.
const SettingKeySlotKernelCanary = "slot_kernel_canary"

// GetSlotKernelCanaryConfig reads the persisted canary state. Missing or
// corrupt values yield an empty (inactive) config.
func (s *SettingService) GetSlotKernelCanaryConfig(ctx context.Context) (slotkernel.CanaryConfig, error) {
	var cfg slotkernel.CanaryConfig
	if s == nil || s.settingRepo == nil {
		return cfg, nil
	}
	raw, err := s.settingRepo.GetValue(ctx, SettingKeySlotKernelCanary)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return cfg, nil
		}
		return cfg, err
	}
	if raw == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return slotkernel.CanaryConfig{}, nil
	}
	return cfg, nil
}

// SetSlotKernelCanaryConfig persists the canary state.
func (s *SettingService) SetSlotKernelCanaryConfig(ctx context.Context, cfg slotkernel.CanaryConfig) error {
	if s == nil || s.settingRepo == nil {
		return errors.New("slot kernel canary: no setting repository")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.settingRepo.Set(ctx, SettingKeySlotKernelCanary, string(raw))
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// slotKernelStoreAdapter 把 SettingService 适配成 slotkernel.SettingStore，
// 让 slotkernel 包不反向依赖 service（避免循环 import）。
type slotKernelStoreAdapter struct {
	svc *SettingService
}

// GetSlotKernelSettingsRaw 返回库里 slot_kernel_settings 的原始 JSON 与更新时间。
func (s *SettingService) GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error) {
	if s == nil || s.settingRepo == nil {
		return "", 0, slotkernel.ErrSettingMissing
	}
	setting, err := s.settingRepo.Get(ctx, SettingKeySlotKernelSettings)
	if err != nil {
		if errors.Is(err, ErrSettingNotFound) {
			return "", 0, slotkernel.ErrSettingMissing
		}
		return "", 0, err
	}
	return setting.Value, setting.UpdatedAt.UnixNano(), nil
}

// SetSlotKernelSettingsRaw 保存原始 JSON；expectedRevision > 0 时要求与库里
// 当前 UpdatedAt 一致（乐观并发控制），不一致返回 slotkernel.ErrRevisionMismatch。
func (s *SettingService) SetSlotKernelSettingsRaw(ctx context.Context, raw string, expectedRevision int64) (int64, error) {
	if s == nil || s.settingRepo == nil {
		return 0, errors.New("slot kernel settings: no setting repository")
	}
	if expectedRevision > 0 {
		setting, err := s.settingRepo.Get(ctx, SettingKeySlotKernelSettings)
		if err != nil {
			if errors.Is(err, ErrSettingNotFound) {
				return 0, slotkernel.ErrRevisionMismatch
			}
			return 0, err
		}
		if setting.UpdatedAt.UnixNano() != expectedRevision {
			return 0, slotkernel.ErrRevisionMismatch
		}
	}
	if err := s.settingRepo.Set(ctx, SettingKeySlotKernelSettings, raw); err != nil {
		return 0, err
	}
	setting, err := s.settingRepo.Get(ctx, SettingKeySlotKernelSettings)
	if err != nil {
		return 0, err
	}
	return setting.UpdatedAt.UnixNano(), nil
}

var (
	slotKernelProviderOnce sync.Once
	slotKernelProviderMu   sync.Mutex
)

// SlotKernelSettingsProvider 返回该 SettingService 的槽内核配置提供器
// （进程内 30s TTL 缓存 + singleflight）。多次调用返回同一个实例。
func (s *SettingService) SlotKernelSettingsProvider() *slotkernel.DefaultSettingsProvider {
	slotKernelProviderMu.Lock()
	defer slotKernelProviderMu.Unlock()
	if s.slotKernelProvider == nil {
		s.slotKernelProvider = slotkernel.NewDefaultSettingsProvider(&slotKernelStoreAdapter{svc: s})
	}
	return s.slotKernelProvider
}

var _ slotkernel.SettingStore = (*slotKernelStoreAdapter)(nil)

func (a *slotKernelStoreAdapter) GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error) {
	return a.svc.GetSlotKernelSettingsRaw(ctx)
}

func (a *slotKernelStoreAdapter) SetSlotKernelSettingsRaw(ctx context.Context, raw string, expectedRevision int64) (int64, error) {
	return a.svc.SetSlotKernelSettingsRaw(ctx, raw, expectedRevision)
}

// SettingKeySlotKernelPin 是槽内核版本灰度 pin：{"version":"2.1.353","percent":5}。
const SettingKeySlotKernelPin = "slot_kernel_pin"

// SlotKernelPin 描述灰度 pin 的目标版本与百分比。
type SlotKernelPin struct {
	Version string `json:"version"`
	Percent int    `json:"percent"`
}

// GetSlotKernelPin 读版本 pin；未配置或非法返回 nil。
func (s *SettingService) GetSlotKernelPin(ctx context.Context) *SlotKernelPin {
	if s == nil || s.settingRepo == nil {
		return nil
	}
	raw, err := s.settingRepo.GetValue(ctx, SettingKeySlotKernelPin)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var pin SlotKernelPin
	if err := json.Unmarshal([]byte(raw), &pin); err != nil {
		return nil
	}
	if pin.Version == "" || pin.Percent < 0 || pin.Percent > 100 {
		return nil
	}
	return &pin
}

// SetSlotKernelPin 保存版本 pin。
func (s *SettingService) SetSlotKernelPin(ctx context.Context, version string, percent int) error {
	if s == nil || s.settingRepo == nil {
		return errors.New("slot kernel pin: no setting repository")
	}
	raw, err := json.Marshal(SlotKernelPin{Version: version, Percent: percent})
	if err != nil {
		return err
	}
	return s.settingRepo.Set(ctx, SettingKeySlotKernelPin, string(raw))
}

// SlotKernelVersionForAccount 按 percent 灰度决定该账号的 pinned 版本；
// 命中返回 pin.Version，未命中返回 current。
func (s *SettingService) SlotKernelVersionForAccount(ctx context.Context, accountID int64, current string) string {
	pin := s.GetSlotKernelPin(ctx)
	if pin == nil || pin.Percent <= 0 {
		return current
	}
	if pin.Version == current {
		return current
	}
	bucket := int64(accountID) % 100
	if bucket < 0 {
		bucket += 100
	}
	if bucket < int64(pin.Percent) {
		return pin.Version
	}
	return current
}

// SettingKeySlotKernelGroupOverrides stores G13 per-group slot kernel
// overrides as a JSON object keyed by group id: {"1001":{"capacity":{"turn_timeout_seconds":240}}}.
const SettingKeySlotKernelGroupOverrides = "slot_kernel_group_overrides"

// SlotKernelGroupOverride returns the raw override JSON for one group, or nil.
func (s *SettingService) SlotKernelGroupOverride(ctx context.Context, groupID int64) []byte {
	if s == nil || s.settingRepo == nil || groupID <= 0 {
		return nil
	}
	raw, err := s.settingRepo.GetValue(ctx, SettingKeySlotKernelGroupOverrides)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var byGroup map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &byGroup); err != nil {
		return nil
	}
	entry, ok := byGroup[strconv.FormatInt(groupID, 10)]
	if !ok {
		return nil
	}
	trimmed := strings.TrimSpace(string(entry))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return []byte(trimmed)
}

package service

import (
	"context"
	"errors"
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

var _ = slotKernelProviderOnce

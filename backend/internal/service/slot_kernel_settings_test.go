//go:build unit

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

// slotKernelFakeRepo 是带 UpdatedAt 与 Set 语义的内存 SettingRepository（只有 Get/Set/GetValue 被适配器使用）。
type slotKernelFakeRepo struct {
	gatewayTTLSettingRepo
	mu  sync.Mutex
	rev map[string]time.Time
}

func newSlotKernelFakeRepo() *slotKernelFakeRepo {
	return &slotKernelFakeRepo{
		gatewayTTLSettingRepo: gatewayTTLSettingRepo{data: map[string]string{}},
		rev:                   map[string]time.Time{},
	}
}

func (r *slotKernelFakeRepo) Get(_ context.Context, key string) (*Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.data[key]
	if !ok {
		return nil, ErrSettingNotFound
	}
	return &Setting{Key: key, Value: v, UpdatedAt: r.rev[key]}, nil
}

func (r *slotKernelFakeRepo) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data[key] = value
	// 保证 revision 单调严格递增（避免同纳秒）
	prev := r.rev[key]
	now := time.Now()
	if !now.After(prev) {
		now = prev.Add(time.Nanosecond)
	}
	r.rev[key] = now
	return nil
}

func (r *slotKernelFakeRepo) GetValue(ctx context.Context, key string) (string, error) {
	s, err := r.Get(ctx, key)
	if err != nil {
		return "", err
	}
	return s.Value, nil
}

func TestSlotKernelSettingsAdapter_GetAndSetWithRevision(t *testing.T) {
	repo := newSlotKernelFakeRepo()
	svc := NewSettingService(repo, &config.Config{})
	ctx := context.Background()

	// 未落库：ErrSettingMissing
	_, _, err := svc.GetSlotKernelSettingsRaw(ctx)
	require.ErrorIs(t, err, slotkernel.ErrSettingMissing)

	// 走 provider 保存合法配置（expectedRevision=0 不做并发检查）
	provider := svc.SlotKernelSettingsProvider()
	saved, rev, err := provider.Set(ctx, []byte(`{"enabled":true,"capacity":{"max_slots":2}}`), 0)
	require.NoError(t, err)
	require.True(t, saved.Enabled)
	require.Equal(t, 2, saved.Capacity.MaxSlots)
	require.Greater(t, rev, int64(0))

	// 读回：走缓存
	got, rev2, err := provider.Get(ctx)
	require.NoError(t, err)
	require.True(t, got.Enabled)
	require.Equal(t, rev, rev2)

	// 过期的 revision → ErrRevisionMismatch
	_, _, err = provider.Set(ctx, []byte(`{"enabled":false}`), rev-1)
	require.ErrorIs(t, err, slotkernel.ErrRevisionMismatch)

	// 正确 revision → 成功，缓存刷新
	updated, rev3, err := provider.Set(ctx, []byte(`{"enabled":false}`), rev)
	require.NoError(t, err)
	require.False(t, updated.Enabled)
	require.NotEqual(t, rev, rev3)
	got2, rev4, err := provider.Get(ctx)
	require.NoError(t, err)
	require.False(t, got2.Enabled)
	require.Equal(t, rev3, rev4)

	// 非法的 JSON 不会落库
	_, _, err = provider.Set(ctx, []byte(`{"enabled":true,"unknown":1}`), rev3)
	require.Error(t, err)
	raw, _, err := svc.GetSlotKernelSettingsRaw(ctx)
	require.NoError(t, err)
	require.NotContains(t, raw, "unknown")
}

func TestSlotKernelSettingsAdapter_ProviderIsSingletonPerService(t *testing.T) {
	svc := NewSettingService(newSlotKernelFakeRepo(), &config.Config{})
	p1 := svc.SlotKernelSettingsProvider()
	p2 := svc.SlotKernelSettingsProvider()
	require.Same(t, p1, p2)
}

func TestGatewayService_SetSlotKernelStoresReference(t *testing.T) {
	g := &GatewayService{}
	require.Nil(t, g.slotKernel)
	svc := NewSettingService(newSlotKernelFakeRepo(), &config.Config{})
	k := slotkernel.NewSlotKernelService(svc.SlotKernelSettingsProvider(), t.TempDir())
	g.SetSlotKernel(k)
	require.Same(t, k, g.slotKernel)
}

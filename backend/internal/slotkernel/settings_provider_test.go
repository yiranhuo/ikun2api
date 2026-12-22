package slotkernel

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeSettingStore struct {
	mu     sync.Mutex
	raw    string
	rev    int64
	gets   atomic.Int64
	sets   atomic.Int64
	getErr error
}

func (f *fakeSettingStore) GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error) {
	f.gets.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return "", 0, f.getErr
	}
	if f.raw == "" {
		return "", 0, ErrSettingMissing
	}
	return f.raw, f.rev, nil
}

func (f *fakeSettingStore) SetSlotKernelSettingsRaw(ctx context.Context, raw string, expectedRevision int64) (int64, error) {
	f.sets.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if expectedRevision > 0 && expectedRevision != f.rev {
		return 0, ErrRevisionMismatch
	}
	f.raw = raw
	f.rev = time.Now().UnixNano()
	return f.rev, nil
}

func TestSettingsCache_TTLAndInvalidate(t *testing.T) {
	store := &fakeSettingStore{raw: `{"enabled":true}`, rev: 111}
	p := NewDefaultSettingsProvider(store)
	clock := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	getNow := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	p.now = getNow

	// 第一次读回源
	s, rev, err := p.Get(context.Background())
	require.NoError(t, err)
	require.True(t, s.Enabled)
	require.Equal(t, int64(111), rev)
	require.Equal(t, int64(1), store.gets.Load())

	// TTL 内重复读走缓存
	for i := 0; i < 5; i++ {
		s2, rev2, err := p.Get(context.Background())
		require.NoError(t, err)
		require.True(t, s2.Enabled)
		require.Equal(t, int64(111), rev2)
	}
	require.Equal(t, int64(1), store.gets.Load())

	// 过 TTL 后再次回源（库里值被外部改了）
	store.mu.Lock()
	store.raw = `{"enabled":false}`
	store.rev = 222
	store.mu.Unlock()
	advance(31 * time.Second)
	s3, rev3, err := p.Get(context.Background())
	require.NoError(t, err)
	require.False(t, s3.Enabled)
	require.Equal(t, int64(222), rev3)
	require.Equal(t, int64(2), store.gets.Load())

	// Invalidate 立即生效，不等 TTL
	store.mu.Lock()
	store.raw = `{"enabled":true}`
	store.rev = 333
	store.mu.Unlock()
	p.Invalidate()
	s4, rev4, err := p.Get(context.Background())
	require.NoError(t, err)
	require.True(t, s4.Enabled)
	require.Equal(t, int64(333), rev4)
	require.Equal(t, int64(3), store.gets.Load())
}

func TestSettingsCache_ErrorFallsBackToDefaultDisabledAndCachesBriefly(t *testing.T) {
	store := &fakeSettingStore{getErr: errors.New("db down")}
	p := NewDefaultSettingsProvider(store)
	clock := time.Unix(1_700_000_000, 0)
	p.now = func() time.Time { return clock }

	s, rev, err := p.Get(context.Background())
	require.Error(t, err)
	require.NotNil(t, s)
	require.False(t, s.Enabled)
	require.Equal(t, int64(0), rev)
	require.Equal(t, int64(1), store.gets.Load())

	// 5s 错误 TTL 内不回源
	s2 := p.GetRuntime(context.Background())
	require.False(t, s2.Enabled)
	require.Equal(t, int64(1), store.gets.Load())

	// 过了 5s 再试（仍然失败但会回源）
	clock = clock.Add(6 * time.Second)
	_, _, _ = p.Get(context.Background())
	require.Equal(t, int64(2), store.gets.Load())
}

func TestSettingsCache_InvalidStoredJSONFailsClosed(t *testing.T) {
	store := &fakeSettingStore{raw: `{"enabled":true,"bogus":1}`, rev: 9}
	p := NewDefaultSettingsProvider(store)
	s, _, err := p.Get(context.Background())
	require.Error(t, err)
	require.False(t, s.Enabled, "fail-closed: invalid stored config must disable the kernel")

	// 通过 Set 写入非法值被拒绝
	_, _, err = p.Set(context.Background(), []byte(`{"enabled":true,"bogus":1}`), 0)
	require.Error(t, err)
	require.Equal(t, int64(0), store.sets.Load())
}

func TestSettingsCache_SetValidatesAndOptimisticConcurrency(t *testing.T) {
	store := &fakeSettingStore{raw: `{"enabled":false}`, rev: 100}
	p := NewDefaultSettingsProvider(store)
	ctx := context.Background()

	// 合法保存 → revision 变化、缓存刷新
	s, rev, err := p.Set(ctx, []byte(`{"enabled":true,"capacity":{"max_slots":2}}`), 0)
	require.NoError(t, err)
	require.True(t, s.Enabled)
	require.NotEqual(t, int64(100), rev)
	got, r2, err := p.Get(ctx)
	require.NoError(t, err)
	require.True(t, got.Enabled)
	require.Equal(t, rev, r2)

	// 用过期的 expectedRevision → ErrRevisionMismatch，库不变
	_, _, err = p.Set(ctx, []byte(`{"enabled":false}`), 100)
	require.ErrorIs(t, err, ErrRevisionMismatch)
	got2, _, _ := p.Get(ctx)
	require.True(t, got2.Enabled)

	// 正确 revision → 成功
	_, _, err = p.Set(ctx, []byte(`{"enabled":false}`), rev)
	require.NoError(t, err)
	got3, _, _ := p.Get(ctx)
	require.False(t, got3.Enabled)
}

func TestSettingsCache_SingleflightCollapsesConcurrentLoads(t *testing.T) {
	store := &fakeSettingStore{raw: `{"enabled":true}`, rev: 5}
	// 让 store 慢一点，让并发调用真的重叠
	slow := &slowSettingStore{fakeSettingStore: store}
	p := NewDefaultSettingsProvider(slow)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _, err := p.Get(context.Background())
			require.NoError(t, err)
			require.True(t, s.Enabled)
		}()
	}
	wg.Wait()
	require.Equal(t, int64(1), store.gets.Load(), "32 concurrent loads must collapse into 1 DB hit")
}

type slowSettingStore struct {
	*fakeSettingStore
}

func (s *slowSettingStore) GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error) {
	time.Sleep(20 * time.Millisecond)
	return s.fakeSettingStore.GetSlotKernelSettingsRaw(ctx)
}

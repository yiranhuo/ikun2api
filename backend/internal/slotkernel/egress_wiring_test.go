//go:build unix

package slotkernel

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func setupFakeLeaseServiceWithRaw(t *testing.T, egressJSON string) (*SlotKernelService, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(fakeLeaseCli), 0o755))
	raw := `{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":"` + cli + `","max_procs":1,"start_timeout_seconds":5},"capacity":{"max_slots":2,"max_slots_per_account":1},"telemetry":{"profile":"off","egress_block":false},"egress":` + egressJSON + `,"wire":{"ring_size":20}}`
	store := &fakeSettingStore{raw: raw, rev: 1}
	provider := NewDefaultSettingsProvider(store)
	svc := NewSlotKernelService(provider, filepath.Join(dir, "slots"))
	return svc, dir
}

func TestEgress_BindProxyWithRequire(t *testing.T) {
	b := NewEgressBinder(testEffectiveConfig(true))
	// binder 默认 require=true，但调用方可以按生效设置显式放宽
	u, err := b.BindProxyWithRequire(context.Background(), 7, false)
	require.NoError(t, err)
	require.Equal(t, "", u)
	// 收紧：无代理 → ErrNoBoundProxy
	_, err = b.BindProxyWithRequire(context.Background(), 7, true)
	require.ErrorIs(t, err, ErrNoBoundProxy)
	// resolver 有值 → 放行
	b.ProxyURLByAccount = func(int64) (string, error) { return "http://127.0.0.1:18910", nil }
	u, err = b.BindProxyWithRequire(context.Background(), 7, true)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:18910", u)
}

func TestEgress_DueForProbe(t *testing.T) {
	b := NewEgressBinder(testEffectiveConfig(true))
	b.DialTimeout = 300 * time.Millisecond
	// 从未探测 → 到期
	require.True(t, b.DueForProbe())
	// 探一次（失败也会刷新 lastCheckedAt）
	_ = b.CheckHealth(context.Background(), "")
	require.False(t, b.DueForProbe())
	// Interval 调小 → 立刻到期
	b.Interval = time.Nanosecond
	time.Sleep(time.Millisecond)
	require.True(t, b.DueForProbe())
}

func TestTryLease_NoProxyWhenRequired(t *testing.T) {
	svc, _ := setupFakeLeaseServiceWithRaw(t, `{"require_bound_proxy":true}`)
	ctx := context.Background()
	// 未注入 binder → TryLease 自建 binder（require=true，无 resolver）→ ErrNoBoundProxy
	_, err := svc.TryLease(ctx, LeaseRequest{AccountID: 21, Model: "claude-opus-4-5"})
	require.ErrorIs(t, err, ErrNoBoundProxy)
	require.Nil(t, svc.GetSlot(21), "无代理不应起槽")

	// 注入 resolver 但返回空 → 仍拒绝
	b := NewEgressBinder(&EffectiveSlotConfig{SlotKernelSettings: *DefaultSlotKernelSettings()})
	b.RequireBoundProxy = true
	b.ProxyURLByAccount = func(int64) (string, error) { return "", nil }
	svc.SetEgressBinder(b)
	_, err = svc.TryLease(ctx, LeaseRequest{AccountID: 21, Model: "claude-opus-4-5"})
	require.ErrorIs(t, err, ErrNoBoundProxy)
	require.False(t, svc.HasCapacity(ctx, 21, nil))
	svc.StopAll(2 * time.Second)
}

func TestTryLease_DegradeAfter3ProbeFailures(t *testing.T) {
	proxyURL := startFakeProxy(t, func(conn net.Conn, target string) {
		_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
	})
	svc, _ := setupFakeLeaseServiceWithRaw(t, `{"require_bound_proxy":true}`)
	ctx := context.Background()
	b := NewEgressBinder(&EffectiveSlotConfig{SlotKernelSettings: *DefaultSlotKernelSettings()})
	b.RequireBoundProxy = true
	b.Interval = 0 // 每次 TryLease 都探测
	b.DialTimeout = 2 * time.Second
	b.ProxyURLByAccount = func(id int64) (string, error) {
		require.Equal(t, int64(31), id)
		return proxyURL, nil
	}
	svc.SetEgressBinder(b)

	// 第 1、2 次失败：未到阈值，租约仍可拿到（放行）
	for i := 1; i <= 2; i++ {
		lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: 31, Model: "claude-opus-4-5"})
		require.NoError(t, err, "probe failure %d must not reject the lease yet", i)
		f, _, _ := b.HealthSnapshot()
		require.Equal(t, i, f)
		lease.Release()
	}
	// 第 3 次：ErrEgressUnhealthy
	_, err := svc.TryLease(ctx, LeaseRequest{AccountID: 31, Model: "claude-opus-4-5"})
	require.ErrorIs(t, err, ErrEgressUnhealthy)
	require.False(t, b.Healthy())
	svc.StopAll(2 * time.Second)
}

func TestTryLease_HealthyProxyPassesProbe(t *testing.T) {
	proxyURL := startFakeProxy(t, func(conn net.Conn, target string) {
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	})
	svc, _ := setupFakeLeaseServiceWithRaw(t, `{"require_bound_proxy":true}`)
	ctx := context.Background()
	b := NewEgressBinder(&EffectiveSlotConfig{SlotKernelSettings: *DefaultSlotKernelSettings()})
	b.RequireBoundProxy = true
	b.Interval = 0
	b.DialTimeout = 2 * time.Second
	b.ProxyURLByAccount = func(int64) (string, error) { return proxyURL, nil }
	svc.SetEgressBinder(b)
	lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: 32, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	require.True(t, b.Healthy())
	f, lastErr, _ := b.HealthSnapshot()
	require.Equal(t, 0, f)
	require.NoError(t, lastErr)
	lease.Release()
	svc.StopAll(2 * time.Second)
}

func TestHasCapacity_NoProxyWhenRequired(t *testing.T) {
	svc, _ := setupFakeLeaseServiceWithRaw(t, `{"require_bound_proxy":true}`)
	ctx := context.Background()
	b := NewEgressBinder(&EffectiveSlotConfig{SlotKernelSettings: *DefaultSlotKernelSettings()})
	b.RequireBoundProxy = true
	b.ProxyURLByAccount = func(int64) (string, error) { return "", nil }
	svc.SetEgressBinder(b)
	require.False(t, svc.HasCapacity(ctx, 41, nil))
	// 管理面 probe 用 accountID=0：不做账号级出口判定（只看容量）
	require.True(t, svc.HasCapacity(ctx, 0, nil))
	// resolver 有代理 → 有容量
	b.ProxyURLByAccount = func(int64) (string, error) { return "http://127.0.0.1:18910", nil }
	require.True(t, svc.HasCapacity(ctx, 41, nil))
	// require=false → 无代理也放行
	svc2, _ := setupFakeLeaseServiceWithRaw(t, `{"require_bound_proxy":false}`)
	require.True(t, svc2.HasCapacity(ctx, 41, nil))
	svc.StopAll(2 * time.Second)
}

//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

type slotEgressFakeRepo struct {
	accounts map[int64]*Account
}

func (r slotEgressFakeRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	return r.accounts[id], nil
}

func TestSlotEgressProxyResolver(t *testing.T) {
	acc := newAnthropicOAuthAccountForPartialUsageTest()
	acc.ID = 77
	acc.Proxy = &Proxy{ID: 9, Protocol: "http", Host: "127.0.0.1", Port: 18910}
	accNoProxy := newAnthropicOAuthAccountForPartialUsageTest()
	accNoProxy.ID = 78
	resolver := slotEgressProxyResolver{repo: slotEgressFakeRepo{accounts: map[int64]*Account{77: acc, 78: accNoProxy}}}

	u, err := resolver.ProxyURLForAccount(77)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:18910", u)

	u, err = resolver.ProxyURLForAccount(78)
	require.NoError(t, err)
	require.Equal(t, "", u)

	u, err = resolver.ProxyURLForAccount(0)
	require.NoError(t, err)
	require.Equal(t, "", u, "probe 的 accountID=0 应返回空")

	// 未知账号（repo 返回 nil）→ 空
	u, err = resolver.ProxyURLForAccount(999)
	require.NoError(t, err)
	require.Equal(t, "", u)

	var _ slotkernel.ProxyResolver = resolver
}

func TestCandidateHasSlotCapacity_SkipsAccountWithoutProxyWhenRequired(t *testing.T) {
	// require_bound_proxy=true：无代理账号调度跳过；有代理账号按容量判定。
	raw := `{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":"CLI_PATH","max_procs":1,"start_timeout_seconds":5},"capacity":{"max_slots":2,"max_slots_per_account":1,"queue_timeout_seconds":30},"telemetry":{"profile":"off","egress_block":false},"egress":{"require_bound_proxy":true,"proxy_health_interval_seconds":30},"http_fallback":{"enabled":false}}`
	svc, _ := newSlotForwardTestService(t, raw)
	defer svc.slotKernel.StopAll(0)
	ctx := context.Background()

	noProxy := newAnthropicOAuthAccountForPartialUsageTest()
	noProxy.ID = 601
	require.False(t, svc.candidateHasSlotCapacity(ctx, noProxy), "require_bound_proxy=true 且账号无代理 → 跳过")

	withProxy := newAnthropicOAuthAccountForPartialUsageTest()
	withProxy.ID = 602
	withProxy.Proxy = &Proxy{ID: 3, Protocol: "http", Host: "127.0.0.1", Port: 18910}
	b := slotkernel.NewEgressBinder(&slotkernel.EffectiveSlotConfig{SlotKernelSettings: *slotkernel.DefaultSlotKernelSettings()})
	b.RequireBoundProxy = true
	b.Interval = 0
	b.ProxyURLByAccount = func(int64) (string, error) { return "http://127.0.0.1:18910", nil }
	svc.slotKernel.SetEgressBinder(b)
	require.True(t, svc.candidateHasSlotCapacity(ctx, withProxy), "有代理且容量可用 → 入选")
}

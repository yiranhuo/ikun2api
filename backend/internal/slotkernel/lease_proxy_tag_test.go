//go:build unix

package slotkernel

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newGateLeaseTestService builds a SlotKernelService whose fake CLI is the lease
// stub from slotkernel_lease_test.go. When egressBlock is true a real local
// TelemetryGate is started and wired into the service, mirroring production.
func newGateLeaseTestService(t *testing.T, egressBlock bool) (*SlotKernelService, *TelemetryGate, string) {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude-fake")
	require.NoError(t, os.WriteFile(cli, []byte(fakeLeaseCli), 0o755))

	settings := DefaultSlotKernelSettings()
	settings.Enabled = true
	settings.Version = "2.1.353"
	settings.Process.CLIPath = cli
	settings.Process.RequiredVersion = "2.1.353"
	settings.Process.MaxProcs = 1
	settings.Process.StartTimeoutSeconds = 5
	settings.Capacity.MaxSlots = 2
	settings.Capacity.MaxSlotsPerAccount = 1
	settings.Egress.RequireBoundProxy = false
	settings.Telemetry.Profile = "off"
	settings.Telemetry.EgressBlock = egressBlock
	raw := mustMarshalJSON(t, settings)

	svc := NewSlotKernelService(
		NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}),
		filepath.Join(dir, "slots"),
	)
	if !egressBlock {
		return svc, nil, ""
	}
	gate := NewTelemetryGate(*svc.Provider().GetRuntime(context.Background()))
	require.NotNil(t, gate)
	gate.SetService(svc)
	gateURL, err := gate.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = gate.Close(context.Background()) })
	svc.SetTelemetryGate(gate, gateURL)
	return svc, gate, gateURL
}

// warmEgressBinder installs an EgressBinder that has just completed a healthy
// local probe, so TryLease's due-for-probe check is false and the test never
// touches the real network.
func warmEgressBinder(t *testing.T, svc *SlotKernelService) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	binder := &EgressBinder{
		TargetHost:  host,
		TargetPort:  port,
		Interval:    time.Hour,
		DialTimeout: time.Second,
	}
	require.NoError(t, binder.CheckHealth(context.Background(), ""))
	svc.SetEgressBinder(binder)
}

func slotEnvValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return strings.TrimPrefix(kv, prefix), true
		}
	}
	return "", false
}

// TestTryLease_TagsTelemetryGateProxyWithAccount：M1 TryLease 在遥测硬闸启用时把槽进程
// 的代理环境变量设成 http://crag-a<账号ID>:x@<gate>，闸门才能把该槽的出站响应归属回
// 账号；两个账号各自的标记互不串号。
func TestTryLease_TagsTelemetryGateProxyWithAccount(t *testing.T) {
	ctx := context.Background()
	svc, gate, gateURL := newGateLeaseTestService(t, true)
	require.NotNil(t, gate)
	warmEgressBinder(t, svc)

	lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: 4242, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	t.Cleanup(func() {
		lease.Release()
		svc.StopAll(2 * time.Second)
	})
	require.NotNil(t, lease.Slot.Proc)

	want := TaggedProxyURL(gateURL, 4242)
	require.Equal(t, "http://crag-a4242:x@"+strings.TrimPrefix(gateURL, "http://"), want)
	got, ok := slotEnvValue(lease.Slot.Proc.cmd.Env, "HTTPS_PROXY")
	require.True(t, ok, "spawned slot process must receive HTTPS_PROXY")
	require.Equal(t, want, got)
	for _, key := range []string{"HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		v, ok := slotEnvValue(lease.Slot.Proc.cmd.Env, key)
		require.True(t, ok, "%s must be set", key)
		require.Equal(t, want, v, "%s must carry the same account-tagged gate URL", key)
	}

	lease2, err := svc.TryLease(ctx, LeaseRequest{AccountID: 77, Model: "claude-opus-4-5"})
	require.NoError(t, err)
	t.Cleanup(func() { lease2.Release() })
	require.NotNil(t, lease2.Slot.Proc)
	got2, ok := slotEnvValue(lease2.Slot.Proc.cmd.Env, "HTTPS_PROXY")
	require.True(t, ok)
	require.Equal(t, TaggedProxyURL(gateURL, 77), got2)
	require.NotEqual(t, got, got2, "each account must get its own marker")
}

// TestTryLease_DoesNotTagProxyWhenGateDisabled：遥测硬闸关闭时（负对照）代理保持调用方
// 传入的原样 URL，不加 crag-a 标记。
func TestTryLease_DoesNotTagProxyWhenGateDisabled(t *testing.T) {
	ctx := context.Background()
	svc, gate, _ := newGateLeaseTestService(t, false)
	require.Nil(t, gate)
	warmEgressBinder(t, svc)

	const upstreamProxy = "http://127.0.0.1:9"
	lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: 4242, Model: "claude-opus-4-5", ProxyURL: upstreamProxy})
	require.NoError(t, err)
	t.Cleanup(func() {
		lease.Release()
		svc.StopAll(2 * time.Second)
	})
	require.NotNil(t, lease.Slot.Proc)
	got, ok := slotEnvValue(lease.Slot.Proc.cmd.Env, "HTTPS_PROXY")
	require.True(t, ok)
	require.Equal(t, upstreamProxy, got)
	require.NotContains(t, got, "crag-a", "gate disabled: proxy URL must not be tagged")
}

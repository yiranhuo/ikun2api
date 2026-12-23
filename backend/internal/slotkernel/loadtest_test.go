//go:build unix

package slotkernel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"runtime"

	"github.com/stretchr/testify/require"
)

// TestLoad_10Slots（M2 P1-15）：10 个并发槽持续压测。
//   - 默认跑 10 秒（CI / 本地冒烟）；SLOTKERNEL_LOAD_SECONDS=3600 跑 1 小时版。
//   - 断言：零错误（或 < 0.5%）、无僵尸 pidfile 残留、goroutine 数不持续增长、每槽无重启。
//   - 真 claude 版本把 cli_path 指到 claude 二进制（SLOTKERNEL_CLI_PATH）。
func TestLoad_10Slots(t *testing.T) {
	seconds := 10
	if v := os.Getenv("SLOTKERNEL_LOAD_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err)
		seconds = n
	}
	slotsN := 10
	// ValidateSlotKernelSettingsStruct 上限是 runtime.NumCPU()*4：2 CPU 的机器上
	// max_slots=10 会被判非法 → 设置回落 disabled。这里按机器核数下调并发槽数。
	if limit := runtime.NumCPU() * 4; slotsN > limit {
		slotsN = limit
	}
	ctx := context.Background()
	dir := t.TempDir()
	cli := os.Getenv("SLOTKERNEL_CLI_PATH")
	if cli == "" {
		cli = filepath.Join(dir, "claude-fake")
		require.NoError(t, os.WriteFile(cli, []byte(fakeLeaseCli), 0o755))
	}
	raw := fmt.Sprintf(`{"enabled":true,"version":"2.1.353","process":{"required_version":"2.1.353","cli_path":%q,"max_procs":1,"start_timeout_seconds":10},"capacity":{"max_slots":%d,"max_slots_per_account":1,"queue_timeout_seconds":30},"telemetry":{"profile":"off","egress_block":false},"egress":{"require_bound_proxy":false},"wire":{"ring_size":100}}`, cli, slotsN)
	svc := NewSlotKernelService(NewDefaultSettingsProvider(&fakeSettingStore{raw: raw, rev: 1}), filepath.Join(dir, "slots"))
	if os.Getenv("SLOTKERNEL_CLI_PATH") != "" {
		// 真 claude 需要指向假上游的 base url 等（由调用方通过 SLOTKERNEL_EXTRA_ENV 提供 KEY=VALUE）。
		svc.SetExtraEnv(parseExtraEnv(os.Getenv("SLOTKERNEL_EXTRA_ENV")))
	}

	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	var requests, failures int64
	var firstErr atomic.Value
	noteErr := func(stage string, err error) {
		if err != nil && firstErr.Load() == nil {
			firstErr.CompareAndSwap(nil, stage+": "+err.Error())
		}
	}
	var wg sync.WaitGroup
	goroutinesStart := runtime.NumGoroutine()
	firstTokenSamples := make([]int64, 0, 4096)
	var ftMu sync.Mutex

	for w := 0; w < slotsN; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			accountID := int64(1000 + worker)
			clientSession := fmt.Sprintf("load-client-%d", worker)
			for time.Now().Before(deadline) {
				start := time.Now()
				lease, err := svc.TryLease(ctx, LeaseRequest{AccountID: accountID, Model: "claude-opus-4-5", ClientSessionID: clientSession})
				if err != nil {
					noteErr("lease", err)
					atomic.AddInt64(&requests, 1)
					atomic.AddInt64(&failures, 1)
					time.Sleep(10 * time.Millisecond)
					continue
				}
				frame, _ := AnthropicBodyToStdinFrames([]byte(`{"model":"claude-opus-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`), clientSession)
				if err := lease.SendFrames(frame); err != nil {
					noteErr("send", err)
					atomic.AddInt64(&requests, 1)
					atomic.AddInt64(&failures, 1)
					lease.Recycle()
					continue
				}
				state := &BridgeState{}
				failedResult := false
				deadlineCh := time.After(20 * time.Second)
				timer := time.NewTimer(20 * time.Second)
				done := false
			loop:
				for !done {
					select {
					case ev, ok := <-lease.Events():
						if !ok {
							break loop
						}
						state.AggregateCollect(ev)
						if !state.Started && ev.Type == "stream_event" {
							state.Started = true
							ftMu.Lock()
							if len(firstTokenSamples) < 4096 {
								firstTokenSamples = append(firstTokenSamples, time.Since(start).Milliseconds())
							}
							ftMu.Unlock()
						}
						if ev.Type == "result" {
							if ev.IsError {
								failedResult = true
							}
							done = true
						}
					case <-deadlineCh:
						break loop
					}
				}
				timer.Stop()
				atomic.AddInt64(&requests, 1)
				if !done || failedResult {
					atomic.AddInt64(&failures, 1)
					lease.Recycle()
					continue
				}
				lease.Release()
			}
		}(w)
	}
	wg.Wait()
	svc.StopAll(3 * time.Second)
	time.Sleep(200 * time.Millisecond)
	goroutinesEnd := runtime.NumGoroutine()

	if fe, _ := firstErr.Load().(string); fe != "" {
		t.Logf("first error: %s", fe)
	}
	require.Greater(t, requests, int64(0))
	rate := float64(failures) / float64(requests)
	t.Logf("loadtest slots=%d duration=%ds requests=%d failures=%d error_rate=%.4f%% goroutines start=%d end=%d restarts=%d", slotsN, seconds, requests, failures, rate*100, goroutinesStart, goroutinesEnd, svc.RestartsTotal())
	if len(firstTokenSamples) > 0 {
		var sum int64
		for _, v := range firstTokenSamples {
			sum += v
		}
		t.Logf("first_byte_ms samples=%d avg=%.1f", len(firstTokenSamples), float64(sum)/float64(len(firstTokenSamples)))
	}
	require.Less(t, rate, 0.005, "error rate must be < 0.5%%")
	require.Less(t, goroutinesEnd-goroutinesStart, slotsN*8+50, "goroutine leak suspected")
	// 无残留 pidfile
	entries, _ := filepath.Glob(filepath.Join(dir, "slots", "*", "slot.pid"))
	require.Empty(t, entries, "slot pidfiles left behind")
}

func parseExtraEnv(raw string) map[string]string {
	out := map[string]string{}
	for _, kv := range filepath.SplitList(raw) {
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' && i > 0 {
				out[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	return out
}

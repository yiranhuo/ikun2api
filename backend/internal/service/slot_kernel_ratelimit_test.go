//go:build unit

package service

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
	"github.com/stretchr/testify/require"
)

// writebackRecorderRepo embeds the shared rate-limit stub and records which
// writeback path the native-response observer chose.
type writebackRecorderRepo struct {
	rateLimitAccountRepoStub

	mu             sync.Mutex
	sessionStatus  []string
	sessionStarts  []*time.Time
	sessionEnds    []*time.Time
	overloadUntil  []time.Time
	extraUpdates   []map[string]any
	getByIDCalls   int
	getByIDAccount int64
}

func (r *writebackRecorderRepo) UpdateSessionWindow(_ context.Context, _ int64, start, end *time.Time, status string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionStatus = append(r.sessionStatus, status)
	r.sessionStarts = append(r.sessionStarts, start)
	r.sessionEnds = append(r.sessionEnds, end)
	return nil
}

func (r *writebackRecorderRepo) SetOverloaded(_ context.Context, _ int64, until time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.overloadUntil = append(r.overloadUntil, until)
	return nil
}

func (r *writebackRecorderRepo) UpdateExtra(ctx context.Context, id int64, updates map[string]any) error {
	r.mu.Lock()
	r.extraUpdates = append(r.extraUpdates, shallowCopyMap(updates))
	r.mu.Unlock()
	return r.rateLimitAccountRepoStub.UpdateExtra(ctx, id, updates)
}

func (r *writebackRecorderRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	r.getByIDCalls++
	r.getByIDAccount = id
	r.mu.Unlock()
	if acc, ok := r.accountsByID[id]; ok {
		return acc, nil
	}
	return nil, nil
}

func (r *writebackRecorderRepo) waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		ok := cond()
		r.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newWritebackTestGateway(account *Account) (*GatewayService, *writebackRecorderRepo) {
	repo := &writebackRecorderRepo{rateLimitAccountRepoStub: rateLimitAccountRepoStub{
		mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{account.ID: account}},
	}}
	rl := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	svc := &GatewayService{accountRepo: repo, rateLimitService: rl}
	return svc, repo
}

func anthropicOAuthWritebackAccount(id int64) *Account {
	return &Account{
		ID:       id,
		Platform: PlatformAnthropic,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"access_token":  "tok",
			"refresh_token": "rt",
		},
	}
}

// TestObserveSlotKernelUpstreamResponse_SuccessUpdatesSessionWindow：2xx 响应走成功路径：
// 读取账号 → UpdateSessionWindow（5h 窗口/状态落库）+ 被动利用率采样，不触发超载冷却。
func TestObserveSlotKernelUpstreamResponse_SuccessUpdatesSessionWindow(t *testing.T) {
	account := anthropicOAuthWritebackAccount(77)
	svc, repo := newWritebackTestGateway(account)
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-status", "allowed")
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(reset.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "0.42")
	headers.Set("anthropic-ratelimit-unified-7d-utilization", "0.10")

	svc.observeSlotKernelUpstreamResponse(77, http.StatusOK, headers, []byte(`{"type":"message"}`))

	repo.waitFor(t, func() bool { return len(repo.sessionStatus) == 1 }, "UpdateSessionWindow call")
	repo.mu.Lock()
	defer repo.mu.Unlock()
	require.Equal(t, int64(77), repo.getByIDAccount)
	require.Equal(t, []string{"allowed"}, repo.sessionStatus)
	require.NotNil(t, repo.sessionEnds[0])
	require.True(t, reset.Equal(*repo.sessionEnds[0]), "window end must be the unified-5h-reset header")
	require.NotNil(t, repo.sessionStarts[0])
	require.True(t, reset.Add(-5*time.Hour).Equal(*repo.sessionStarts[0]), "window start is end-5h")
	require.Empty(t, repo.overloadUntil, "success path must not overload the account")
	var sampled bool
	for _, upd := range repo.extraUpdates {
		if _, ok := upd["session_window_utilization"]; ok {
			sampled = true
		}
	}
	require.True(t, sampled, "passive utilization must be sampled from 2xx headers")
}

// TestObserveSlotKernelUpstreamResponse_529SetsOverload：529 走 HandleUpstreamError →
// handle529 → SetOverloaded；不是成功路径，不写 session window。
func TestObserveSlotKernelUpstreamResponse_529SetsOverload(t *testing.T) {
	account := anthropicOAuthWritebackAccount(77)
	svc, repo := newWritebackTestGateway(account)

	svc.observeSlotKernelUpstreamResponse(77, 529, http.Header{}, []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))

	repo.waitFor(t, func() bool { return len(repo.overloadUntil) == 1 }, "SetOverloaded call")
	repo.mu.Lock()
	defer repo.mu.Unlock()
	require.Empty(t, repo.sessionStatus, "529 must not be treated as a success")
	require.True(t, repo.overloadUntil[0].After(time.Now()), "overload cooldown must be in the future")
}

// TestObserveSlotKernelUpstreamResponse_429WindowExhaustedMarksRateLimited：
// Anthropic 429 + unified 5h rejected + reset → SetRateLimited(reset) + 利用率采样。
func TestObserveSlotKernelUpstreamResponse_429WindowExhaustedMarksRateLimited(t *testing.T) {
	account := anthropicOAuthWritebackAccount(77)
	svc, repo := newWritebackTestGateway(account)
	reset := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(reset.Unix(), 10))
	headers.Set("anthropic-ratelimit-unified-5h-utilization", "1")
	body := []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"rate limit reached"}}`)

	svc.observeSlotKernelUpstreamResponse(77, http.StatusTooManyRequests, headers, body)

	repo.waitFor(t, func() bool { return repo.rateLimitedCalls == 1 }, "SetRateLimited call")
	repo.mu.Lock()
	defer repo.mu.Unlock()
	require.Equal(t, int64(77), repo.lastRateLimitedID)
	require.True(t, reset.Equal(repo.lastRateLimitedAt), "rate limit reset must come from unified-5h-reset")
	require.Empty(t, repo.sessionStatus, "429 must not call UpdateSessionWindow")
	require.Empty(t, repo.overloadUntil, "429 must not set an overload cooldown")
}

// TestObserveSlotKernelUpstreamResponse_Guards：nil / 非法账号 / 未知账号全部安全返回，
// 不启动 goroutine、不 panic、不对 repo 做无谓工作。
func TestObserveSlotKernelUpstreamResponse_Guards(t *testing.T) {
	var nilSvc *GatewayService
	require.NotPanics(t, func() { nilSvc.observeSlotKernelUpstreamResponse(1, 200, http.Header{}, nil) })
	require.False(t, nilSvc.slotKernelWritebackInstalled())

	svcNoRL := &GatewayService{}
	require.False(t, svcNoRL.slotKernelWritebackInstalled())
	require.NotPanics(t, func() { svcNoRL.observeSlotKernelUpstreamResponse(1, 200, http.Header{}, nil) })

	account := anthropicOAuthWritebackAccount(77)
	svc, repo := newWritebackTestGateway(account)
	require.True(t, svc.slotKernelWritebackInstalled())
	svc.observeSlotKernelUpstreamResponse(0, 200, http.Header{}, nil)
	svc.observeSlotKernelUpstreamResponse(-3, 500, http.Header{}, nil)
	time.Sleep(50 * time.Millisecond)
	repo.mu.Lock()
	require.Equal(t, 0, repo.getByIDCalls, "non-positive account id must return before any repo work")
	repo.mu.Unlock()

	// Unknown account id: repo returns nil → goroutine exits cleanly, no writes.
	svc.observeSlotKernelUpstreamResponse(4242, 200, http.Header{}, nil)
	repo.waitFor(t, func() bool { return repo.getByIDCalls == 1 }, "GetByID for unknown account")
	time.Sleep(20 * time.Millisecond)
	repo.mu.Lock()
	require.Empty(t, repo.sessionStatus)
	repo.mu.Unlock()
}

// TestSetSlotKernel_InstallsResponseObserver：SetSlotKernel 在 rateLimitService 与
// accountRepo 都在位时把 observeSlotKernelUpstreamResponse 装到槽内核响应观测点；
// 通过真实 TelemetryGate.OnAPIResponse 入口触发一次 529 回写。
func TestSetSlotKernel_InstallsResponseObserver(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	account := anthropicOAuthWritebackAccount(77)
	repo := &writebackRecorderRepo{rateLimitAccountRepoStub: rateLimitAccountRepoStub{
		mockAccountRepoForGemini: mockAccountRepoForGemini{accountsByID: map[int64]*Account{77: account}},
	}}
	svc.accountRepo = repo
	svc.rateLimitService = NewRateLimitService(repo, nil, &config.Config{}, nil, nil)

	k := svc.slotKernel
	require.NotPanics(t, func() { svc.SetSlotKernel(nil) })
	svc.SetSlotKernel(k)
	require.True(t, svc.slotKernelWritebackInstalled())

	gateSettings := *k.Provider().GetRuntime(context.Background())
	gateSettings.Telemetry.EgressBlock = true
	gateSettings.Telemetry.BlockedHosts = []string{"api.anthropic.com"}
	gate := slotkernel.NewTelemetryGate(gateSettings)
	require.NotNil(t, gate)
	gate.SetService(k)
	require.NotNil(t, gate.OnAPIResponse)
	gate.OnAPIResponse(77, 529, http.Header{}, []byte(`{"type":"error","error":{"type":"overloaded_error"}}`))

	repo.waitFor(t, func() bool { return len(repo.overloadUntil) == 1 }, "observer installed by SetSlotKernel")
	repo.mu.Lock()
	defer repo.mu.Unlock()
	require.Equal(t, int64(77), repo.getByIDAccount)
}

// TestSetSlotKernel_NoRateLimitServiceLeavesObserverUnset：没有限流服务时不安装
// 回写 observer；门仍然记录计费观测，但绝不触发账号写回。
func TestSetSlotKernel_NoRateLimitServiceLeavesObserverUnset(t *testing.T) {
	svc, _ := newSlotForwardTestService(t, slotForwardSettingsOn)
	k := svc.slotKernel
	svc.SetSlotKernel(k)
	require.False(t, svc.slotKernelWritebackInstalled())

	gateSettings := *k.Provider().GetRuntime(context.Background())
	gateSettings.Telemetry.EgressBlock = true
	gateSettings.Telemetry.BlockedHosts = []string{"api.anthropic.com"}
	gate := slotkernel.NewTelemetryGate(gateSettings)
	require.NotNil(t, gate)
	gate.SetService(k)
	before := k.BillingSnapshot().ObservedCount
	require.NotPanics(t, func() {
		gate.OnAPIResponse(77, 529, http.Header{}, []byte(`{"type":"error","error":{"type":"overloaded_error"}}`))
	})
	require.Equal(t, before+1, k.BillingSnapshot().ObservedCount)
}

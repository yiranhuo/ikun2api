package slotkernel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// SlotKernelService 是槽内核的进程内入口（M1：只提供 Ensure/Stop，尚未接入网关）。
// 持有：配置提供器 + 每个槽的运行态 + 调度锁。M2 起由 GatewayService 在转发路径上
// 调 Ensure 拿一个 ready 的槽。
type SlotKernelService struct {
	provider *DefaultSettingsProvider
	egress   *EgressBinder
	baseDir  string

	mu    sync.Mutex
	slots map[string]*Slot
	// 账号 → 槽 id
	byAccount map[int64]string
	// 槽 id → 启动时用的模型（模型变了要重起进程，不能复用）
	slotModel      map[string]string
	slotProxyBound map[string]bool
	// 槽 id → 启动/复用时的客户端会话 id（会话变了不能复用同一转录）
	slotClientSession map[string]string
	// 在途租约（每账号最多一个在途，M2 语义：同账号串行）
	leased map[int64]bool
	// 正在冷启的账号（防止并发重复起进程）
	starting map[int64]bool
	// drain 的账号（不再接受新租约）
	drained map[int64]bool

	// extraEnv 由网关在 M2 注入（槽进程的上游地址/凭据等）；只有在 process.env_allow
	// 里显式列出的键才会被 BuildSlotEnv 采用，禁止键一律丢弃。
	extraEnv map[string]string

	// M2/M4：会话存储、指标、漂移环、遥测闸计数
	sessionMu sync.RWMutex
	sessions  SessionStore

	metricsMu sync.Mutex
	metrics   *Metrics

	driftMu sync.Mutex
	drift   *DriftRing

	telemetryMu      sync.Mutex
	telemetryBlocked map[string]*BlockedHit
	telemetryTotal   int64
	requestsOutcome  map[string]int64
	restartsTotal    int64
	lastDriftScore   float64
	driftAlert       bool
	billing          *BillingMonitor
	nowFn            func() time.Time
	gate             *TelemetryGate
	gateURL          string
	// responseObserverFn 是网关注入的账号限流回写回调（见 SetResponseObserver）。
	responseObserverFn func(accountID int64, statusCode int, header http.Header, body []byte)
	versionPinMu       sync.Mutex
	versionPinReader   VersionPinReader
	// upstreamErrorObserverFn is invoked synchronously (gate goroutine) as soon
	// as a response with status >= 400 is seen, before the body is read.
	upstreamErrorObserverFn func(accountID int64, statusCode int, header http.Header, body []byte)
	// canary 是 mimic 模板灰度控制器（P1-2，见 canary.go）；惰性创建。
	canary *TemplateCanary
	// lastModelByAccount 记录闸门最近一次观测到的上游请求模型（供 429/529 回写按模型冷却）。
	lastModelByAccount map[int64]string
}

// NewSlotKernelService 构造服务。baseDir 是槽运行目录的根（每个槽一个子目录）。
//
// baseDir is normalised to an absolute path: slot-relative env values
// (CLAUDE_CONFIG_DIR/HOME/TMPDIR) are handed to the native CLI, which runs
// with cmd.Dir = crag.working_dir. A relative baseDir made the kernel resolve
// those paths against the server cwd while the CLI resolved them against its
// own cwd, so the seeded .claude.json identity was written to a directory the
// CLI never read.
func NewSlotKernelService(provider *DefaultSettingsProvider, baseDir string) *SlotKernelService {
	if abs, err := filepath.Abs(baseDir); err == nil {
		baseDir = abs
	}
	return &SlotKernelService{
		provider:           provider,
		baseDir:            baseDir,
		slots:              map[string]*Slot{},
		byAccount:          map[int64]string{},
		slotModel:          map[string]string{},
		slotProxyBound:     map[string]bool{},
		slotClientSession:  map[string]string{},
		leased:             map[int64]bool{},
		starting:           map[int64]bool{},
		drained:            map[int64]bool{},
		telemetryBlocked:   map[string]*BlockedHit{},
		requestsOutcome:    map[string]int64{},
		billing:            NewBillingMonitor(),
		lastModelByAccount: map[int64]string{},
		nowFn:              time.Now,
	}
}

// SetEgressBinder 注入出口代理绑定器（测试或生产环境）。
func (s *SlotKernelService) SetEgressBinder(b *EgressBinder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.egress = b
}

// SetExtraEnv 设置传给槽进程的额外环境变量（受 process.env_allow 白名单约束）。
func (s *SlotKernelService) SetExtraEnv(env map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extraEnv = env
}

// Provider 返回设置提供器。
func (s *SlotKernelService) Provider() *DefaultSettingsProvider { return s.provider }

// SetTelemetryGate 注入已启动的遥测硬闸及其监听地址。之后新起的槽进程把
// 代理指向该地址（进程内拦截遥测；非遥测流量由闸门透传）。
func (s *SlotKernelService) SetTelemetryGate(g *TelemetryGate, url string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.gate = g
	if url != "" {
		s.gateURL = url
	}
	s.mu.Unlock()
}

// ensureTelemetryGate 在配置启用了遥测硬闸但闸门还没起来时惰性启动它
// （设置项在运行期从 false 打开时，ProvideSlotKernelService 启动那一刻的闸门是 nil）。
func (s *SlotKernelService) ensureTelemetryGate(settings *SlotKernelSettings) {
	if s == nil || settings == nil || !settings.Enabled || !settings.Telemetry.EgressBlock {
		return
	}
	s.mu.Lock()
	already := s.gate != nil
	s.mu.Unlock()
	if already {
		return
	}
	gate := NewTelemetryGate(*settings)
	if gate == nil {
		return
	}
	gate.SetService(s)
	url, err := gate.Start()
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.gate == nil {
		s.gate = gate
		s.gateURL = url
	}
	s.mu.Unlock()
}

// TelemetryGate 返回当前硬闸（可为 nil）。
func (s *SlotKernelService) TelemetryGate() *TelemetryGate {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gate
}

// SlotDir 返回某个槽的运行目录。
func (s *SlotKernelService) SlotDir(slotID string) string {
	return filepath.Join(s.baseDir, slotID)
}

// Ensure 为账号确保一个 ready 的槽（M1 最小实现：按 accountID 复用已有 ready 槽；
// 不存在或已 dead 则按配置决定是否拉起新进程）。
// 配置 enabled=false 时直接返回 ErrKernelDisabled —— 调用方（M2 转发）应走 HTTP 回退。
var ErrKernelDisabled = errors.New("slotkernel: slot kernel disabled by settings")

func (s *SlotKernelService) Ensure(ctx context.Context, accountID int64, model string, proxyURL string) (*Slot, error) {
	if s == nil || s.provider == nil {
		return nil, ErrKernelDisabled
	}
	settings := s.provider.GetRuntime(ctx)
	if settings == nil || !settings.Enabled {
		return nil, ErrKernelDisabled
	}
	cfg := &EffectiveSlotConfig{SlotKernelSettings: *settings, AccountID: accountID, Source: "global"}

	s.mu.Lock()
	if slotID, ok := s.byAccount[accountID]; ok {
		if slot, ok2 := s.slots[slotID]; ok2 && (slot.StateOf() == SlotReady || slot.StateOf() == SlotBusy) {
			s.mu.Unlock()
			return slot, nil
		}
	}
	s.mu.Unlock()

	// 出口绑定（require_bound_proxy=true 且没有代理 → 拒绝）
	egress := s.egress
	if egress == nil {
		egress = NewEgressBinder(cfg)
	}
	boundProxy, err := egress.BindProxyWithRequire(ctx, accountID, cfg.Egress.RequireBoundProxy)
	if err != nil {
		return nil, err
	}
	if boundProxy == "" {
		boundProxy = proxyURL
	}
	if egress.DueForProbe() {
		if herr := egress.CheckHealthForAccount(ctx, accountID, boundProxy); herr != nil && errors.Is(herr, ErrEgressUnhealthy) {
			return nil, herr
		}
	}

	slotID := fmt.Sprintf("acct-%d", accountID)
	slot := NewSlot(slotID, accountID)
	if err := slot.Transition(SlotStarting); err != nil {
		return nil, err
	}
	slotDir := s.SlotDir(slotID)
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		return nil, fmt.Errorf("slotkernel: mkdir slot dir: %w", err)
	}
	s.mu.Lock()
	extraEnv := s.extraEnv
	s.mu.Unlock()
	proc, err := StartCcProcess(ctx, cfg, slotDir, boundProxy, ProcessOptions{Model: model, ExtraEnv: extraEnv})
	if err != nil {
		_ = slot.Transition(SlotDead)
		return nil, err
	}
	slot.Proc = proc
	if err := slot.Transition(SlotReady); err != nil {
		_ = proc.Stop(2 * time.Second)
		return nil, err
	}
	s.mu.Lock()
	s.slots[slotID] = slot
	s.byAccount[accountID] = slotID
	s.mu.Unlock()
	return slot, nil
}

// StopAll 停掉所有槽（服务关闭时调用）。
func (s *SlotKernelService) StopAll(graceful time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	slots := make([]*Slot, 0, len(s.slots))
	for _, sl := range s.slots {
		slots = append(slots, sl)
	}
	s.mu.Unlock()
	for _, sl := range slots {
		if sl.Proc != nil {
			_ = sl.Proc.Stop(graceful)
		}
		// 进程已停：MCP 初始化状态与挂起调用作废。
		sl.MCP().Reset()
		_ = sl.Transition(SlotDead)
	}
}

// GetSlot 返回账号当前绑定的槽（不存在返回 nil）。
func (s *SlotKernelService) GetSlot(accountID int64) *Slot {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byAccount[accountID]
	if !ok {
		return nil
	}
	return s.slots[id]
}

// ConfiguredExtraEnv 返回 SetExtraEnv 注入的额外环境变量副本（供 cragkernel 复用）。
func (s *SlotKernelService) ConfiguredExtraEnv() map[string]string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.extraEnv))
	for k, v := range s.extraEnv {
		out[k] = v
	}
	return out
}

// EgressBinder 返回当前注入的出口绑定器（可为 nil）。
func (s *SlotKernelService) EgressBinder() *EgressBinder {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.egress
}

// EnsureTelemetryGate 导出 ensureTelemetryGate 供 cragkernel 惰性启动硬闸。
func (s *SlotKernelService) EnsureTelemetryGate(settings *SlotKernelSettings) {
	s.ensureTelemetryGate(settings)
}

// NewSlotMCP 返回一个空的 SDK MCP 状态机（供 cragkernel 的逐轮进程使用）。
func NewSlotMCP() *SlotMCP { return newSlotMCP() }

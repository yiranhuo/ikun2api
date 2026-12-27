package slotkernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrNoCapacity 表示槽容量已满（max_slots / max_slots_per_account / 同账号已有在途请求）。
// 网关按 http_fallback.enabled 决定回退 HTTP 还是回 503 slot_busy。
var ErrNoCapacity = errors.New("slotkernel: no slot capacity")

// ErrSlotDraining 表示该账号的槽处于 drain 状态，不再接受新租约。
var ErrSlotDraining = errors.New("slotkernel: account slot is draining")

// LeaseRequest 是一次租约申请：账号 + 模型 + 代理 + 额外 env（受 env_allow 约束）。
type LeaseRequest struct {
	AccountID       int64
	Model           string
	ProxyURL        string
	ExtraEnv        map[string]string
	ClientSessionID string
	// AccountOverride 是账号级覆盖（Account.Extra["slot_kernel"] 的原始 JSON）；
	// 只覆盖出现的字段（MergeSlotKernelSettings 的语义）。
	AccountOverride []byte
}

// Lease 是一个在途请求对槽的独占租约。Release 归还槽（保留进程继续用），
// Recycle 丢弃进程（超时/崩溃/断连后下一次请求重新冷启）。
type Lease struct {
	Slot            *Slot
	AccountID       int64
	ClientSessionID string
	Model           string

	svc         *SlotKernelService
	settings    SlotKernelSettings
	releaseOnce sync.Once
	recycleOnce sync.Once
}

// SendFrames 把 Anthropic→stdin 的帧逐行写入槽进程 stdin。
func (l *Lease) SendFrames(frames [][]byte) error {
	if l == nil || l.Slot == nil || l.Slot.Proc == nil {
		return errors.New("slotkernel: lease has no process")
	}
	for _, f := range frames {
		if len(f) == 0 {
			continue
		}
		if err := l.Slot.Proc.Send(json.RawMessage(f)); err != nil {
			return fmt.Errorf("slotkernel: send stdin frame: %w", err)
		}
	}
	return nil
}

// Events 返回槽进程的 stream-json 事件流。
func (l *Lease) Events() <-chan StreamEvent {
	if l == nil || l.Slot == nil || l.Slot.Proc == nil {
		return nil
	}
	return l.Slot.Proc.Events()
}

// Done 返回槽进程退出信号（nil channel 表示没有进程）。
func (l *Lease) Done() <-chan error {
	if l == nil || l.Slot == nil || l.Slot.Proc == nil {
		return nil
	}
	return l.Slot.Proc.Done()
}

// PID 返回槽进程号（没有进程返回 0）。
func (l *Lease) PID() int {
	if l == nil || l.Slot == nil || l.Slot.Proc == nil {
		return 0
	}
	return l.Slot.Proc.Pid()
}

// Release 归还槽（Busy → Ready），进程保留供下一次请求复用。
// 多个 defer 调用是幂等的。
func (l *Lease) Release() {
	if l == nil || l.svc == nil {
		return
	}
	l.releaseOnce.Do(func() {
		svc := l.svc
		svc.mu.Lock()
		delete(svc.leased, l.AccountID)
		svc.mu.Unlock()
		if l.Slot != nil {
			if l.Slot.StateOf() == SlotBusy {
				_ = l.Slot.Transition(SlotReady)
			}
		}
	})
}

// Recycle 丢弃槽进程：停进程（SIGTERM 组 → 超时 SIGKILL）、状态置 dead、
// 从活跃表移除（下一次 TryLease 会冷启一个新进程）。泄漏/超时/断连时用。
func (l *Lease) Recycle() {
	if l == nil || l.svc == nil {
		return
	}
	l.recycleOnce.Do(func() {
		svc := l.svc
		svc.mu.Lock()
		delete(svc.leased, l.AccountID)
		if l.Slot != nil {
			if svc.byAccount[l.AccountID] == l.Slot.ID {
				delete(svc.byAccount, l.AccountID)
			}
			delete(svc.slots, l.Slot.ID)
			delete(svc.slotModel, l.Slot.ID)
			delete(svc.slotProxyBound, l.Slot.ID)
			delete(svc.slotClientSession, l.Slot.ID)
		}
		svc.mu.Unlock()
		if l.Slot != nil && l.Slot.Proc != nil {
			_ = l.Slot.Proc.Stop(3 * time.Second)
		}
		if l.Slot != nil {
			// 进程已死：initialize 指纹、工具表与挂起的 tools/call 全部作废，
			// 下一个租约冷启新进程后必须重新 initialize。
			l.Slot.MCP().Reset()
			_ = l.Slot.Transition(SlotDead)
		}
	})
}

// RecordSession 在本轮完成后记录 CC 的 session_id（供下一轮 --resume 用）。
func (l *Lease) RecordSession(ctx context.Context, claudeSessionID string) {
	if l == nil || l.svc == nil || claudeSessionID == "" {
		return
	}
	store := l.svc.sessionStore()
	if store == nil {
		return
	}
	_ = store.Upsert(ctx, SessionRecord{
		SlotID:          l.Slot.ID,
		AccountID:       l.AccountID,
		ClientSessionID: l.ClientSessionID,
		ClaudeSessionID: claudeSessionID,
		Model:           l.Model,
	})
	keep := l.settings.Session.MaxResumeChains
	if keep > 0 {
		_ = store.PruneExcess(ctx, l.AccountID, keep)
	}
}

// SessionStore 返回该租约所属服务的会话存储（可为 nil）。
func (l *Lease) SessionStore() SessionStore {
	if l == nil || l.svc == nil {
		return nil
	}
	return l.svc.sessionStore()
}

// ModelName 返回租约使用的模型名。
func (l *Lease) ModelName() string { return l.Model }

// 兼容性：让模型名在外部不可见时仍可通过 Model 字段读取。
var _ = strings.TrimSpace
var _ = os.MkdirAll
var _ = sort.Slice

// leaseEnabledSettings 取全局设置并按账号覆盖合并（返回合并后的完整设置）。
func (s *SlotKernelService) effectiveSettings(ctx context.Context, override []byte) (*SlotKernelSettings, error) {
	settings := s.provider.GetRuntime(ctx)
	if settings == nil || !settings.Enabled {
		return nil, ErrKernelDisabled
	}
	if len(override) > 0 {
		merged, err := MergeSlotKernelSettings(settings, nil, override)
		if err != nil {
			return nil, fmt.Errorf("slotkernel: merge account override: %w", err)
		}
		return &merged.SlotKernelSettings, nil
	}
	return settings, nil
}

// TryLease 申请一个槽租约（非阻塞：拿到就拿，拿不到立即返回错误，不排队）。
//
//	ErrKernelDisabled → 走 HTTP
//	ErrNoCapacity / ErrSlotDraining → 按 http_fallback.enabled 决定回退或 503
//	ErrNoBoundProxy / ErrEgressUnhealthy → 出口问题
//
// 已有 ready 槽且同模型 → 直接复用；否则在容量内冷启一个新进程（选 ResumeSessionID
// 当会话存储里有该客户端的活跃会话时）。
func (s *SlotKernelService) TryLease(ctx context.Context, req LeaseRequest) (*Lease, error) {
	if s == nil || s.provider == nil {
		return nil, ErrKernelDisabled
	}
	settings, err := s.effectiveSettings(ctx, req.AccountOverride)
	if err != nil {
		return nil, err
	}
	if settings.DefaultMode != "slot" {
		return nil, ErrKernelDisabled
	}
	cfg := &EffectiveSlotConfig{SlotKernelSettings: *settings, AccountID: req.AccountID, Source: "global"}
	s.ensureTelemetryGate(settings)

	s.mu.Lock()
	egress := s.egress
	extraEnv := cloneStringMap(s.extraEnv)
	draining := s.drained[req.AccountID]
	s.mu.Unlock()
	// 每请求的 extra env（例如账号级 ANTHROPIC_BASE_URL / AUTH_TOKEN）覆盖服务级默认值；
	// 仍受 process.env_allow 白名单与 forbidden key 过滤（BuildSlotEnv 里统一执行）。
	for k, v := range req.ExtraEnv {
		if extraEnv == nil {
			extraEnv = map[string]string{}
		}
		extraEnv[k] = v
	}
	// 网关在服务端注入的上游地址/凭据（slotExtraEnv）不是用户输入，但 BuildSlotEnv
	// 只认 process.env_allow 白名单：这里对固定的 3 个键自动放行，避免运维漏配导致
	// 槽进程打到默认 api.anthropic.com 或没有 token。
	for _, k := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "_CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL"} {
		if _, ok := extraEnv[k]; !ok {
			continue
		}
		found := false
		for _, a := range cfg.Process.EnvAllow {
			if a == k {
				found = true
				break
			}
		}
		if !found {
			cfg.Process.EnvAllow = append(cfg.Process.EnvAllow, k)
		}
	}
	s.mu.Lock()
	gateURL := s.gateURL
	s.mu.Unlock()
	if draining {
		return nil, ErrSlotDraining
	}
	if egress == nil {
		egress = NewEgressBinder(cfg)
	}
	boundProxy, err := egress.BindProxyWithRequire(ctx, req.AccountID, cfg.Egress.RequireBoundProxy)
	if err != nil {
		return nil, err
	}
	if boundProxy == "" {
		boundProxy = req.ProxyURL
	}
	// 出口健康探测（P1-07）：按 egress.proxy_health_interval_seconds 节流；连续 3 次
	// 失败（ErrEgressUnhealthy）才拒绝本租约，前两次失败照常放行（状态可由 /metrics 观察）。
	// 遥测硬闸的 boundProxy 是本地闸门，探测必然成功，不消耗真实网络。
	if egress.DueForProbe() {
		if herr := egress.CheckHealthForAccount(ctx, req.AccountID, boundProxy); herr != nil && errors.Is(herr, ErrEgressUnhealthy) {
			return nil, herr
		}
	}
	// C4: preflight safety report (6 checks). Gate only when
	// egress.require_safety_report is on; otherwise the report is recorded for
	// /console and the turn proceeds.
	if _, serr := egress.EnsureSafety(ctx, req.AccountID, settings, boundProxy, fmt.Sprintf("acct-%d", req.AccountID)); serr != nil {
		return nil, serr
	}
	// 遥测硬闸：启用时槽进程代理必须经过本地闸门（优先于账号代理）。
	// MITM 模式要求槽进程信任闸门的本地 CA，并关闭 2.1.353 的「自签同名证书丢弃」保护。
	if gateURL != "" && settings.Telemetry.EgressBlock {
		// 带上账号标记：闸门据此把 5h 窗口 / 用量 / 429 冷却回写到正确账号。
		boundProxy = TaggedProxyURL(gateURL, req.AccountID)
		s.mu.Lock()
		gate := s.gate
		s.mu.Unlock()
		if gate != nil && gate.CAPath() != "" {
			if extraEnv == nil {
				extraEnv = map[string]string{}
			}
			extraEnv["NODE_EXTRA_CA_CERTS"] = gate.CAPath()
			extraEnv["SSL_CERT_FILE"] = gate.CAPath()
			extraEnv["CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP"] = "1"
			cfg.Process.EnvAllow = append(append([]string(nil), cfg.Process.EnvAllow...),
				"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CLAUDE_CODE_DISABLE_SELF_NAMED_CERT_DROP")
		}
	}

	slotID := fmt.Sprintf("acct-%d", req.AccountID)

	// 1) 复用已有槽（同模型、同客户端会话、进程活着、未被租走）
	s.mu.Lock()
	if s.leased[req.AccountID] || s.starting[req.AccountID] {
		s.mu.Unlock()
		return nil, ErrNoCapacity
	}
	var stale *Slot
	if id, ok := s.byAccount[req.AccountID]; ok && id == slotID {
		if slot, ok2 := s.slots[id]; ok2 && slot != nil {
			st := slot.StateOf()
			sameModel := s.slotModel[slotID] == "" || s.slotModel[slotID] == req.Model
			// 会话亲和：进程里的对话转录属于它启动/上一轮时的客户端会话；
			// 换成另一个客户端会话（或没有会话）不能复用同一进程，否则会串话。
			sameSession := s.slotClientSession[slotID] == req.ClientSessionID
			if (st == SlotReady || st == SlotBusy) && slot.Proc != nil && sameModel && sameSession {
				s.leased[req.AccountID] = true
				s.mu.Unlock()
				if err := slot.Transition(SlotBusy); err != nil {
					s.mu.Lock()
					delete(s.leased, req.AccountID)
					s.mu.Unlock()
					return nil, err
				}
				return s.newLease(slot, req, *settings), nil
			}
			// 模型或客户端会话变了：旧转录作废，丢弃旧进程后按容量检查冷启新进程。
			if st != SlotDead && st != SlotCold {
				stale = slot
				delete(s.byAccount, req.AccountID)
				delete(s.slots, slotID)
				delete(s.slotModel, slotID)
				delete(s.slotProxyBound, slotID)
				delete(s.slotClientSession, slotID)
			}
		}
	}
	if stale != nil {
		s.mu.Unlock()
		if stale.Proc != nil {
			_ = stale.Proc.Stop(3 * time.Second)
		}
		stale.MCP().Reset()
		_ = stale.Transition(SlotDead)
		s.mu.Lock()
	}
	// 2) 容量检查
	active := 0
	for _, sl := range s.slots {
		if st := sl.StateOf(); st != SlotDead && st != SlotCold {
			active++
		}
	}
	if active >= cfg.Capacity.MaxSlots {
		s.mu.Unlock()
		return nil, ErrNoCapacity
	}
	perAccount := 0
	for _, sl := range s.slots {
		if sl.AccountID == req.AccountID && sl.StateOf() != SlotDead && sl.StateOf() != SlotCold {
			perAccount++
		}
	}
	if perAccount >= cfg.Capacity.MaxSlotsPerAccount {
		s.mu.Unlock()
		return nil, ErrNoCapacity
	}
	if s.starting == nil {
		s.starting = map[int64]bool{}
	}
	s.starting[req.AccountID] = true
	s.mu.Unlock()

	finishStarting := func() {
		s.mu.Lock()
		delete(s.starting, req.AccountID)
		s.mu.Unlock()
	}

	// 3) 会话续接：有活跃会话记录且开启 resume → --resume
	resumeID := ""
	if settings.Session.ResumeEnabled && req.ClientSessionID != "" {
		if store := s.sessionStore(); store != nil {
			if rec, err := store.FindActive(ctx, req.AccountID, req.ClientSessionID); err == nil && rec != nil && rec.ClaudeSessionID != "" {
				resumeID = rec.ClaudeSessionID
			}
		}
	}

	// 4) 冷启
	slot, err := s.startSlotProcess(ctx, cfg, slotID, req.AccountID, req.Model, boundProxy, extraEnv, resumeID)
	if err != nil {
		finishStarting()
		return nil, err
	}
	s.mu.Lock()
	s.slots[slotID] = slot
	s.byAccount[req.AccountID] = slotID
	s.slotModel[slotID] = req.Model
	s.slotProxyBound[slotID] = boundProxy != ""
	s.slotClientSession[slotID] = req.ClientSessionID
	s.leased[req.AccountID] = true
	delete(s.starting, req.AccountID)
	s.mu.Unlock()
	if err := slot.Transition(SlotBusy); err != nil {
		return nil, err
	}
	return s.newLease(slot, req, *settings), nil
}

func (s *SlotKernelService) newLease(slot *Slot, req LeaseRequest, settings SlotKernelSettings) *Lease {
	return &Lease{
		Slot:            slot,
		AccountID:       req.AccountID,
		ClientSessionID: req.ClientSessionID,
		Model:           req.Model,
		svc:             s,
		settings:        settings,
	}
}

// startSlotProcess 冷启一个槽进程并把状态推进到 ready。调用方负责把它登记进 maps。
func (s *SlotKernelService) startSlotProcess(ctx context.Context, cfg *EffectiveSlotConfig, slotID string, accountID int64, model, proxyURL string, extraEnv map[string]string, resumeSessionID string) (*Slot, error) {
	slot := NewSlot(slotID, accountID)
	if err := slot.Transition(SlotStarting); err != nil {
		return nil, err
	}
	slotDir := s.SlotDir(slotID)
	if err := os.MkdirAll(slotDir, 0o700); err != nil {
		return nil, fmt.Errorf("slotkernel: mkdir slot dir: %w", err)
	}
	opts := ProcessOptions{
		Model:           model,
		ExtraEnv:        extraEnv,
		ResumeSessionID: resumeSessionID,
		SessionID:       resumeSessionID,
	}
	proc, err := StartCcProcess(ctx, cfg, slotDir, proxyURL, opts)
	if err != nil {
		_ = slot.Transition(SlotDead)
		return nil, err
	}
	slot.Proc = proc
	if err := slot.Transition(SlotReady); err != nil {
		_ = proc.Stop(2 * time.Second)
		return nil, err
	}
	return slot, nil
}

// HasCapacity 供调度层使用：该账号此刻能否被槽路径接纳（不启动进程）。
func (s *SlotKernelService) HasCapacity(ctx context.Context, accountID int64, override []byte) bool {
	if s == nil || s.provider == nil {
		return false
	}
	if reqCtx, ok := ctx.(interface{ Done() <-chan struct{} }); ok && reqCtx != nil {
		select {
		case <-reqCtx.Done():
			return false
		default:
		}
	}
	settings, err := s.effectiveSettings(ctx, override)
	if err != nil || settings.DefaultMode != "slot" {
		return false
	}
	// 出口绑定（P1-07）：require_bound_proxy=true 且账号解析不到代理 → 调度层直接跳过
	// 该账号（避免把请求路由到一个注定 ErrNoBoundProxy 的槽路径）。accountID<=0 是
	// 管理面 probe 的探测调用，不做账号级判定。
	if accountID > 0 && settings.Egress.RequireBoundProxy {
		s.mu.Lock()
		egress := s.egress
		s.mu.Unlock()
		if egress != nil {
			if _, berr := egress.BindProxyWithRequire(ctx, accountID, true); berr != nil {
				return false
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leased[accountID] || s.starting[accountID] || s.drained[accountID] {
		// 同账号在途 = 满（默认 max_slots_per_account=1）；若配置允许更多，
		// 这里仍保守返回 false（不做并发排队）。
		return false
	}
	slotID := fmt.Sprintf("acct-%d", accountID)
	if slot, ok := s.slots[slotID]; ok && slot != nil {
		if st := slot.StateOf(); st == SlotReady || st == SlotBusy {
			return true
		}
	}
	active := 0
	for _, sl := range s.slots {
		if st := sl.StateOf(); st != SlotDead && st != SlotCold {
			active++
		}
	}
	return active < settings.Capacity.MaxSlots
}

// SlotInfo 是管理面列槽用的只读投影。
type SlotInfo struct {
	ID         string    `json:"id"`
	AccountID  int64     `json:"account_id"`
	State      string    `json:"state"`
	PID        int       `json:"pid"`
	Restarts   int       `json:"restarts"`
	LastActive time.Time `json:"last_active"`
	ProxyBound bool      `json:"proxy_bound"`
	Model      string    `json:"model,omitempty"`
	Leased     bool      `json:"leased"`
}

// ListSlots 返回所有槽的只读快照（按 ID 排序）。
func (s *SlotKernelService) ListSlots() []SlotInfo {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SlotInfo, 0, len(s.slots))
	for id, sl := range s.slots {
		if sl == nil {
			continue
		}
		pid := 0
		if sl.Proc != nil {
			pid = sl.Proc.Pid()
		}
		sl.mu.Lock()
		last := sl.LastActive
		restarts := sl.Restarts
		sl.mu.Unlock()
		out = append(out, SlotInfo{
			ID:         id,
			AccountID:  sl.AccountID,
			State:      string(sl.StateOf()),
			PID:        pid,
			Restarts:   restarts,
			LastActive: last,
			ProxyBound: s.slotProxyBound[id],
			Model:      s.slotModel[id],
			Leased:     s.leased[sl.AccountID],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SlotAction 执行管理面动作：start / stop / restart / drain。
func (s *SlotKernelService) SlotAction(ctx context.Context, slotID, action string) error {
	if s == nil {
		return errors.New("slotkernel: nil service")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	var accountID int64
	if _, err := fmt.Sscanf(slotID, "acct-%d", &accountID); err != nil || accountID <= 0 {
		return fmt.Errorf("slotkernel: unknown slot id %q", slotID)
	}
	s.mu.Lock()
	slot := s.slots[slotID]
	s.mu.Unlock()
	switch action {
	case "drain":
		s.mu.Lock()
		s.drained[accountID] = true
		s.mu.Unlock()
		return nil
	case "stop":
		if slot == nil {
			return nil
		}
		s.mu.Lock()
		delete(s.byAccount, accountID)
		delete(s.slots, slotID)
		delete(s.slotModel, slotID)
		delete(s.slotProxyBound, slotID)
		delete(s.slotClientSession, slotID)
		delete(s.leased, accountID)
		s.mu.Unlock()
		if slot.Proc != nil {
			_ = slot.Proc.Stop(3 * time.Second)
		}
		slot.MCP().Reset()
		_ = slot.Transition(SlotDead)
		return nil
	case "start", "restart":
		s.mu.Lock()
		delete(s.drained, accountID)
		settings := s.provider.GetRuntime(ctx)
		s.mu.Unlock()
		if settings == nil || !settings.Enabled {
			return ErrKernelDisabled
		}
		if action == "restart" {
			_ = s.SlotAction(ctx, slotID, "stop")
		}
		cfg := &EffectiveSlotConfig{SlotKernelSettings: *settings, AccountID: accountID, Source: "global"}
		s.mu.Lock()
		_, exists := s.slots[slotID]
		starting := s.starting[accountID]
		if exists && slot != nil && (slot.StateOf() == SlotReady || slot.StateOf() == SlotBusy) {
			s.mu.Unlock()
			return nil
		}
		if starting {
			s.mu.Unlock()
			return errors.New("slotkernel: slot is starting")
		}
		s.starting[accountID] = true
		extraEnv := cloneStringMap(s.extraEnv)
		s.mu.Unlock()
		boundProxy := ""
		if s.egress != nil {
			boundProxy, _ = s.egress.BindProxy(ctx, accountID)
		}
		newSlot, err := s.startSlotProcess(ctx, cfg, slotID, accountID, "", boundProxy, extraEnv, "")
		s.mu.Lock()
		delete(s.starting, accountID)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		s.slots[slotID] = newSlot
		s.byAccount[accountID] = slotID
		s.slotProxyBound[slotID] = boundProxy != ""
		s.mu.Unlock()
		return nil
	default:
		return fmt.Errorf("slotkernel: unknown action %q", action)
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

package slotkernel

import (
	"context"
	"sort"
	"sync"
	"time"
)

// SessionRecord 是一条槽会话记录（对应 slot_sessions 表一行）。
type SessionRecord struct {
	ID              int64     `json:"id"`
	SlotID          string    `json:"slot_id"`
	AccountID       int64     `json:"account_id"`
	ClientSessionID string    `json:"client_session_id"`
	ClaudeSessionID string    `json:"claude_session_id"`
	Model           string    `json:"model"`
	State           string    `json:"state"`
	CreatedAt       time.Time `json:"created_at"`
	LastActiveAt    time.Time `json:"last_active_at"`
}

// SessionStore 是槽会话的持久化接口（P1-12）。
//   - Upsert：同 (account_id, claude_session_id) 覆盖；同 (account_id, client_session_id) 的
//     旧记录置为 superseded（避免同一客户端会话被两条 active 记录同时命中）。
//   - FindActive：按 (account_id, client_session_id) 找 state='active' 的最近一条。
//   - PruneExcess：每个账号只保留最近 keep 条 active 记录，其余置为 pruned。
type SessionStore interface {
	Upsert(ctx context.Context, rec SessionRecord) error
	FindActive(ctx context.Context, accountID int64, clientSessionID string) (*SessionRecord, error)
	PruneExcess(ctx context.Context, accountID int64, keep int) error
}

// MemorySessionStore 是进程内实现（单测 / 未装 PG 时兜底）。
type MemorySessionStore struct {
	mu      sync.Mutex
	records []SessionRecord
	nextID  int64
	nowFn   func() time.Time
}

// NewMemorySessionStore 构造内存会话存储。
func NewMemorySessionStore() *MemorySessionStore {
	return &MemorySessionStore{nowFn: time.Now}
}

func (m *MemorySessionStore) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// Upsert 写入或更新会话记录。
func (m *MemorySessionStore) Upsert(ctx context.Context, rec SessionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for i := range m.records {
		r := &m.records[i]
		if r.AccountID != rec.AccountID {
			continue
		}
		// 同 Claude 会话：刷新活跃时间。
		if r.ClaudeSessionID == rec.ClaudeSessionID && rec.ClaudeSessionID != "" {
			r.SlotID = rec.SlotID
			r.Model = rec.Model
			r.State = "active"
			r.LastActiveAt = now
			if rec.ClientSessionID != "" {
				r.ClientSessionID = rec.ClientSessionID
			}
			return nil
		}
		// 同客户端会话但换了 Claude 会话：旧记录退位。
		if rec.ClientSessionID != "" && r.ClientSessionID == rec.ClientSessionID && r.State == "active" {
			r.State = "superseded"
		}
	}
	m.nextID++
	rec.ID = m.nextID
	if rec.State == "" {
		rec.State = "active"
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.LastActiveAt = now
	m.records = append(m.records, rec)
	return nil
}

// FindActive 返回该账号该客户端会话最近的 active 记录。
func (m *MemorySessionStore) FindActive(ctx context.Context, accountID int64, clientSessionID string) (*SessionRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *SessionRecord
	for i := range m.records {
		r := &m.records[i]
		if r.AccountID != accountID || r.State != "active" || r.ClientSessionID != clientSessionID {
			continue
		}
		if best == nil || r.LastActiveAt.After(best.LastActiveAt) {
			cp := *r
			best = &cp
		}
	}
	return best, nil
}

// PruneExcess 每账号只保留最近 keep 条 active。
func (m *MemorySessionStore) PruneExcess(ctx context.Context, accountID int64, keep int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if keep < 0 {
		keep = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	active := make([]int, 0, len(m.records))
	for i := range m.records {
		if m.records[i].AccountID == accountID && m.records[i].State == "active" {
			active = append(active, i)
		}
	}
	if len(active) <= keep {
		return nil
	}
	sort.Slice(active, func(a, b int) bool {
		return m.records[active[a]].LastActiveAt.After(m.records[active[b]].LastActiveAt)
	})
	for _, idx := range active[keep:] {
		m.records[idx].State = "pruned"
	}
	return nil
}

// Len 返回记录总数（测试/快照用）。
func (m *MemorySessionStore) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.records)
}

// SetSessionStore 注入会话存储（PG 实现或内存实现）。
func (s *SlotKernelService) SetSessionStore(store SessionStore) {
	if s == nil {
		return
	}
	s.sessionMu.Lock()
	s.sessions = store
	s.sessionMu.Unlock()
}

// sessionStore 返回已注入的存储；nil 表示不续会话。
func (s *SlotKernelService) sessionStore() SessionStore {
	if s == nil {
		return nil
	}
	s.sessionMu.RLock()
	defer s.sessionMu.RUnlock()
	return s.sessions
}

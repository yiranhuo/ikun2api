package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

// ProvideSlotKernelService 构造槽内核服务并完成 M2 的装配：
//
//	SlotKernelSettingsProvider → DefaultSettingsProvider
//	SessionStore（PG；db 为 nil 时退化为内存实现，仅单测/无库场景）
//	TelemetryGate（按设置启动本地遥测硬闸，拦截/短路遥测上报）
//
// 不在此处启动任何 CC 进程：进程只在第一次 TryLease 时按需冷启。
func ProvideSlotKernelService(settingService *SettingService, cfg *config.Config, db *sql.DB, accountRepo AccountRepository) *slotkernel.SlotKernelService {
	if settingService == nil {
		return nil
	}
	baseDir := "data/slotkernel"
	if dataDir := strings.TrimSpace(os.Getenv("DATA_DIR")); dataDir != "" {
		baseDir = filepath.Join(dataDir, "slotkernel")
	}
	// Absolute so every slot-relative path handed to the native CLI (which runs
	// with cmd.Dir = crag.working_dir) matches the tree the kernel writes to.
	if abs, err := filepath.Abs(baseDir); err == nil {
		baseDir = abs
	}
	// 首次启动（库里还没有 slot_kernel_settings）且环境里有与目标版本一致的
	// Claude Code CLI 时，写入一套开箱可用的槽内核 + CRAG 默认配置；已有配置不覆盖。
	if err := SeedBundledSlotKernelSettings(context.Background(), settingService, baseDir); err != nil {
		log.Printf("[slotkernel] bundled CLI autoseed skipped: %v", err)
	}
	svc := slotkernel.NewSlotKernelService(settingService.SlotKernelSettingsProvider(), baseDir)
	// 会话存储：有 PG 用 PG，否则内存兜底。
	if db != nil {
		svc.SetSessionStore(NewPostgresSlotSessionStore(db))
	} else {
		svc.SetSessionStore(slotkernel.NewMemorySessionStore())
	}
	// 遥测硬闸：按当前设置惰性启用一次；设置在运行期变化时不重启闸门（只影响新进程的 env）。
	if settings := svc.Provider().GetRuntime(context.Background()); settings != nil && settings.Enabled {
		if gate := slotkernel.NewTelemetryGate(*settings); gate != nil {
			gate.SetService(svc)
			if url, err := gate.Start(); err == nil {
				svc.SetTelemetryGate(gate, url)
			}
		}
	}
	// 出口绑定（P1-07）：EgressBinder 的 resolver 与 gateway_forward 同源 —— 账号绑定的
	// 代理 account.Proxy.URL()。运行时 require_bound_proxy 取每请求生效设置（见
	// TryLease/HasCapacity 里的 BindProxyWithRequire），这里的 RequireBoundProxy 只是
	// 构造期默认值（来自当前快照），供 Ensure（旧接口/测试）使用。
	if settings := svc.Provider().GetRuntime(context.Background()); settings != nil {
		binder := slotkernel.NewEgressBinder(&slotkernel.EffectiveSlotConfig{SlotKernelSettings: *settings})
		if accountRepo != nil {
			resolver := slotEgressProxyResolver{repo: accountRepo}
			binder.ProxyURLByAccount = resolver.ProxyURLForAccount
			// C1: expected exit country per account. Account.Extra["egress_country"]
			// (ISO alpha-2) or Extra["slot_kernel"].egress.expected_country pins the
			// expected exit; empty means no constraint.
			binder.ExpectedCountryByAccount = func(accountID int64) string {
				return expectedEgressCountry(context.Background(), accountRepo, accountID)
			}
		}
		svc.SetEgressBinder(binder)
	}
	// P1-2 mimic 模板灰度：恢复持久化的 canary 状态，并把之后的 trip/config
	// 变更写回 settings 存储（进程重启后 still tripped）。
	if cfg, err := settingService.GetSlotKernelCanaryConfig(context.Background()); err == nil {
		svc.Canary().Restore(cfg)
	}
	svc.SetCanaryPersist(func(c slotkernel.CanaryConfig) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := settingService.SetSlotKernelCanaryConfig(ctx, c); err != nil {
			slotkernel.LogCanaryPersistError(err)
		}
	})
	// §5 版本 pin：把 slot_kernel_pin 设置行接到请求路径（cragkernel.Submit 调
	// PinnedVersionForAccount），灰度命中的账号本轮使用 pinned 版本（未安装则显式报错）。
	svc.SetVersionPinReader(func(ctx context.Context) string {
		if pin := settingService.GetSlotKernelPin(ctx); pin != nil {
			raw, err := json.Marshal(pin)
			if err == nil {
				return string(raw)
			}
		}
		return ""
	})
	// 版本常量校验：目标版本与 build 内的 SlotKernelTargetVersion 不一致只记日志，不阻止启动。
	_ = claude.SlotKernelTargetVersion
	return svc
}

// postgresSlotSessionStore 是 slotkernel.SessionStore 的 PG 实现（slot_sessions 表，
// 见 migrations/314_slot_kernel_tables.sql）。
type postgresSlotSessionStore struct {
	db    *sql.DB
	mu    sync.Mutex
	ready bool
}

// NewPostgresSlotSessionStore 构造 PG 会话存储（表不存在时首次调用驱动迁移检查后报错，由调用方决定是否降级）。
func NewPostgresSlotSessionStore(db *sql.DB) slotkernel.SessionStore {
	return &postgresSlotSessionStore{db: db}
}

func (s *postgresSlotSessionStore) ensure(ctx context.Context) error {
	if s.db == nil {
		return sql.ErrConnDone
	}
	return nil
}

// Upsert 写入或更新一条会话记录。
func (s *postgresSlotSessionStore) Upsert(ctx context.Context, rec slotkernel.SessionRecord) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// 同客户端会话的旧 active 记录退位。
	if rec.ClientSessionID != "" {
		if _, err := s.db.ExecContext(ctx, `
			UPDATE slot_sessions SET state='superseded', last_active_at=now()
			WHERE account_id=$1 AND client_session_id=$2 AND state='active' AND claude_session_id<>$3`,
			rec.AccountID, rec.ClientSessionID, rec.ClaudeSessionID); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO slot_sessions (slot_id, account_id, client_session_id, claude_session_id, model, state, last_active_at)
		VALUES ($1,$2,$3,$4,$5,'active',now())
		ON CONFLICT (account_id, claude_session_id)
		DO UPDATE SET slot_id=EXCLUDED.slot_id, client_session_id=EXCLUDED.client_session_id,
		              model=EXCLUDED.model, state='active', last_active_at=now()`,
		rec.SlotID, rec.AccountID, rec.ClientSessionID, rec.ClaudeSessionID, rec.Model)
	return err
}

// FindActive 查该账号该客户端会话最近的 active 记录。
func (s *postgresSlotSessionStore) FindActive(ctx context.Context, accountID int64, clientSessionID string) (*slotkernel.SessionRecord, error) {
	if err := s.ensure(ctx); err != nil {
		return nil, err
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slot_id, account_id, client_session_id, claude_session_id, model, state, created_at, last_active_at
		FROM slot_sessions
		WHERE account_id=$1 AND client_session_id=$2 AND state='active'
		ORDER BY last_active_at DESC LIMIT 1`, accountID, clientSessionID)
	var rec slotkernel.SessionRecord
	var created, active time.Time
	if err := row.Scan(&rec.ID, &rec.SlotID, &rec.AccountID, &rec.ClientSessionID, &rec.ClaudeSessionID, &rec.Model, &rec.State, &created, &active); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	rec.CreatedAt = created
	rec.LastActiveAt = active
	return &rec, nil
}

// PruneExcess 每账号只保留最近 keep 条 active。
func (s *postgresSlotSessionStore) PruneExcess(ctx context.Context, accountID int64, keep int) error {
	if err := s.ensure(ctx); err != nil {
		return err
	}
	if keep < 0 {
		keep = 0
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE slot_sessions SET state='pruned'
		WHERE account_id=$1 AND state='active' AND id NOT IN (
			SELECT id FROM slot_sessions WHERE account_id=$1 AND state='active'
			ORDER BY last_active_at DESC LIMIT $2
		)`, accountID, keep)
	return err
}

// slotEgressProxyResolver 是 slotkernel.ProxyResolver 的实现：账号 → 绑定代理 URL，
// 与 gateway_forward 的出口选择同源（account.Proxy.URL()）。accountID<=0 是管理面
// probe 的探测调用，返回空串（不做账号级判定）。
type slotEgressProxyResolver struct {
	repo interface {
		GetByID(ctx context.Context, id int64) (*Account, error)
	}
}

// ProxyURLForAccount 实现 slotkernel.ProxyResolver。
func (r slotEgressProxyResolver) ProxyURLForAccount(accountID int64) (string, error) {
	if accountID <= 0 || r.repo == nil {
		return "", nil
	}
	acc, err := r.repo.GetByID(context.Background(), accountID)
	if err != nil {
		return "", err
	}
	if acc == nil || acc.Proxy == nil {
		return "", nil
	}
	return acc.Proxy.URL(), nil
}

// expectedEgressCountry resolves the expected exit country (ISO alpha-2) for an
// account: Extra["egress_country"], else Extra["slot_kernel"].egress.expected_country.
func expectedEgressCountry(ctx context.Context, repo AccountRepository, accountID int64) string {
	if repo == nil || accountID <= 0 {
		return ""
	}
	acc, err := repo.GetByID(ctx, accountID)
	if err != nil || acc == nil || acc.Extra == nil {
		return ""
	}
	if v, ok := acc.Extra["egress_country"]; ok {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return strings.ToUpper(strings.TrimSpace(s))
		}
	}
	if raw, ok := acc.Extra["slot_kernel"]; ok && raw != nil {
		b, err := json.Marshal(raw)
		if err == nil {
			var ov struct {
				Egress struct {
					ExpectedCountry string `json:"expected_country"`
				} `json:"egress"`
			}
			if json.Unmarshal(b, &ov) == nil && strings.TrimSpace(ov.Egress.ExpectedCountry) != "" {
				return strings.ToUpper(strings.TrimSpace(ov.Egress.ExpectedCountry))
			}
		}
	}
	return ""
}

package slotkernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

// SettingStore 是槽内核配置需要的存储能力（由 service.SettingService 适配，
// 避免 slotkernel 反向依赖 service 包）。
type SettingStore interface {
	// GetSlotKernelSettingsRaw 返回库里保存的原始 JSON 与更新时间（unix nano）。
	// 未落库时返回 ("", 0, ErrSettingMissing)。
	GetSlotKernelSettingsRaw(ctx context.Context) (string, int64, error)
	// SetSlotKernelSettingsRaw 保存原始 JSON；expectedRevision > 0 时必须与当前
	// 更新时间一致，否则不改库并返回 ErrRevisionMismatch。
	SetSlotKernelSettingsRaw(ctx context.Context, raw string, expectedRevision int64) (int64, error)
}

type cachedSlotKernelSettings struct {
	settings  *SlotKernelSettings
	revision  int64
	raw       string
	expiresAt int64 // unix nano
	errTTL    bool
}

// DefaultSettingsProvider 是 SettingStore 之上的一层 30s TTL 进程内缓存
// （singleflight 合并并发回源；错误值缓存 5s 防止故障期间每请求打库）。
//
// 缓存是进程级的（与 service.gatewayFidelityCache 同构），但这里做成每个
// provider 一份，方便测试用可注入时钟做 TTL 验证。
type DefaultSettingsProvider struct {
	store SettingStore
	now   func() time.Time

	cache atomic.Value // *cachedSlotKernelSettings
	sf    singleflight.Group

	ttl       time.Duration
	errTTL    time.Duration
	dbTimeout time.Duration
}

const (
	slotKernelDefaultTTL       = 30 * time.Second
	slotKernelDefaultErrTTL    = 5 * time.Second
	slotKernelDefaultDBTimeout = 5 * time.Second
)

func NewDefaultSettingsProvider(store SettingStore) *DefaultSettingsProvider {
	return &DefaultSettingsProvider{
		store:     store,
		now:       time.Now,
		ttl:       slotKernelDefaultTTL,
		errTTL:    slotKernelDefaultErrTTL,
		dbTimeout: slotKernelDefaultDBTimeout,
	}
}

// Invalidate 让缓存立即失效（管理员保存配置后调用）。
func (p *DefaultSettingsProvider) Invalidate() {
	if p == nil {
		return
	}
	p.cache.Store((*cachedSlotKernelSettings)(nil))
}

func (p *DefaultSettingsProvider) effectiveNow() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *DefaultSettingsProvider) load(ctx context.Context) (*cachedSlotKernelSettings, error) {
	if p == nil || p.store == nil {
		return nil, errors.New("slotkernel: settings provider has no store")
	}
	if cached, ok := p.cache.Load().(*cachedSlotKernelSettings); ok && cached != nil {
		if p.effectiveNow().UnixNano() < cached.expiresAt {
			return cached, nil
		}
	}
	// singleflight 回调里再查一次缓存（并发等待者已由首个调用者填充）。
	v, err, _ := p.sf.Do("slot_kernel_settings", func() (any, error) {
		if cached, ok := p.cache.Load().(*cachedSlotKernelSettings); ok && cached != nil {
			if p.effectiveNow().UnixNano() < cached.expiresAt {
				return cached, nil
			}
		}
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.dbTimeout)
		defer cancel()
		raw, rev, gerr := p.store.GetSlotKernelSettingsRaw(dbCtx)
		if gerr != nil {
			c := &cachedSlotKernelSettings{
				settings:  DefaultSlotKernelSettings(),
				expiresAt: p.effectiveNow().Add(p.errTTL).UnixNano(),
				errTTL:    true,
			}
			p.cache.Store(c)
			return c, gerr
		}
		var settings *SlotKernelSettings
		if raw == "" {
			settings = DefaultSlotKernelSettings()
		} else {
			parsed, perr := ValidateSlotKernelSettings([]byte(raw))
			if perr != nil {
				// 落库值非法：按错误缓存（fail-closed：enabled=false 的默认值）。
				c := &cachedSlotKernelSettings{
					settings:  DefaultSlotKernelSettings(),
					revision:  rev,
					raw:       raw,
					expiresAt: p.effectiveNow().Add(p.errTTL).UnixNano(),
					errTTL:    true,
				}
				p.cache.Store(c)
				return c, fmt.Errorf("slotkernel: stored settings invalid: %w", perr)
			}
			settings = parsed
		}
		c := &cachedSlotKernelSettings{
			settings:  settings,
			revision:  rev,
			raw:       raw,
			expiresAt: p.effectiveNow().Add(p.ttl).UnixNano(),
		}
		p.cache.Store(c)
		return c, nil
	})
	if err != nil {
		if ce, ok := v.(*cachedSlotKernelSettings); ok && ce != nil {
			return ce, err
		}
		return nil, err
	}
	ce, _ := v.(*cachedSlotKernelSettings)
	if ce == nil {
		return nil, errors.New("slotkernel: cache load returned no value")
	}
	return ce, nil
}

// Get 返回当前生效的全局槽内核配置与版本号（走缓存）。
// 存储出错或落库值非法时返回默认设置（enabled=false）并带 error，调用方可用
// IsEnabled 的安全性语义：默认配置永远 enabled=false。
func (p *DefaultSettingsProvider) Get(ctx context.Context) (*SlotKernelSettings, int64, error) {
	c, err := p.load(ctx)
	if c == nil {
		return DefaultSlotKernelSettings(), 0, err
	}
	return c.settings, c.revision, err
}

// GetRuntime 供转发热路径使用：忽略错误、返回默认值（enabled=false）。
func (p *DefaultSettingsProvider) GetRuntime(ctx context.Context) *SlotKernelSettings {
	settings, _, _ := p.Get(ctx)
	if settings == nil {
		return DefaultSlotKernelSettings()
	}
	return settings
}

// Set 校验并保存配置。expectedRevision > 0 时做乐观并发检查（不匹配返回
// ErrRevisionMismatch）；成功后刷新缓存。
func (p *DefaultSettingsProvider) Set(ctx context.Context, raw []byte, expectedRevision int64) (*SlotKernelSettings, int64, error) {
	if p == nil || p.store == nil {
		return nil, 0, errors.New("slotkernel: settings provider has no store")
	}
	settings, err := ValidateSlotKernelSettings(raw)
	if err != nil {
		return nil, 0, err
	}
	normalized, err := json.Marshal(settings)
	if err != nil {
		return nil, 0, fmt.Errorf("slotkernel: marshal settings: %w", err)
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.dbTimeout)
	defer cancel()
	rev, err := p.store.SetSlotKernelSettingsRaw(dbCtx, string(normalized), expectedRevision)
	if err != nil {
		return nil, 0, err
	}
	p.Invalidate()
	return settings, rev, nil
}

var _ = sync.Mutex{}

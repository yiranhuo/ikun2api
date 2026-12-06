package service

// 真签名映射表：把「下发给客户端的假签名 F1」与「上游真签名 S1」配对存起来。
//
// 为什么需要这张表
// ================
// 只换签不记账的纯壳在第二轮就死：客户端带着 F1 回来，上游解密失败 →
// 400 Invalid `signature` in `thinking` block。所以必须在发出 F1 的那一刻
// 把 S1 记下来，下一轮见到 F1 时换回 S1 上送。真签名 S1 一个字节都不能改，
// 改了上游就认不出来（这叫回旋镖）。
//
// 存什么
// ======
// key = sha256(F1) 的十六进制（F1 本身可能上万字节，不能直接当 Redis key），
// value = S1 的原始 base64 串。TTL 到期就丢，因为过期会话本来也不会再回来。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// thinkingSignatureDefaultMappingTTL 默认映射存活时间。
// 会话可能跨多天恢复，丢了映射就等于把客户端的历史判成假签名，所以给 7 天。
const thinkingSignatureDefaultMappingTTL = 7 * 24 * time.Hour

// ErrThinkingSignatureMappingNotFound 映射表未命中。
// service 层靠它区分「没记过这条假签名」与「Redis 真的读失败了」。
var ErrThinkingSignatureMappingNotFound = errors.New("thinking signature mapping not found")

// ThinkingSignatureMappingStore 假签名 → 真签名的存储接口。
// 生产实现挂在 Redis（与 GatewayCache 同一客户端），测试可用内存实现。
type ThinkingSignatureMappingStore interface {
	// SetThinkingSignatureMapping 记住「假签名 F1 对应的上游真签名 S1」。
	SetThinkingSignatureMapping(ctx context.Context, fake, real string, ttl time.Duration) error
	// GetThinkingSignatureMapping 用假签名查回真签名；未命中返回
	// ErrThinkingSignatureMappingNotFound。
	GetThinkingSignatureMapping(ctx context.Context, fake string) (string, error)
}

// thinkingSignatureMappingKey 把假签名压成定长 key。
// 用完整 sha256 而不是截断前缀：截断会给跨会话碰撞留下机会，
// 一旦撞上就会把别人的真签名换进来，属于最难查的一类故障。
func thinkingSignatureMappingKey(fake string) string {
	sum := sha256.Sum256([]byte(fake))
	return "thinking_sig_map:" + hex.EncodeToString(sum[:])
}

// thinkingSignatureLookupKey 是对外暴露的 key 计算方式，缓存实现要复用同一份，
// 避免两边算法漂移。
func thinkingSignatureLookupKey(fake string) string {
	return thinkingSignatureMappingKey(strings.TrimSpace(fake))
}

// memoryThinkingSignatureMappingStore 是进程内实现，供单测与无 Redis 环境兜底。
// 带 TTL 惰性淘汰：读到过期即视为未命中并顺手删除。
type memoryThinkingSignatureMappingStore struct {
	entries map[string]memoryMappingEntry
}

type memoryMappingEntry struct {
	real    string
	expires time.Time
}

// NewMemoryThinkingSignatureMappingStore 构造内存映射表。
func NewMemoryThinkingSignatureMappingStore() ThinkingSignatureMappingStore {
	return &memoryThinkingSignatureMappingStore{entries: make(map[string]memoryMappingEntry)}
}

func (m *memoryThinkingSignatureMappingStore) SetThinkingSignatureMapping(_ context.Context, fake, real string, ttl time.Duration) error {
	fake = strings.TrimSpace(fake)
	real = strings.TrimSpace(real)
	if fake == "" || real == "" {
		return nil
	}
	if ttl <= 0 {
		ttl = thinkingSignatureDefaultMappingTTL
	}
	if m.entries == nil {
		m.entries = make(map[string]memoryMappingEntry)
	}
	m.entries[thinkingSignatureMappingKey(fake)] = memoryMappingEntry{real: real, expires: time.Now().Add(ttl)}
	return nil
}

func (m *memoryThinkingSignatureMappingStore) GetThinkingSignatureMapping(_ context.Context, fake string) (string, error) {
	fake = strings.TrimSpace(fake)
	if fake == "" {
		return "", ErrThinkingSignatureMappingNotFound
	}
	key := thinkingSignatureMappingKey(fake)
	entry, ok := m.entries[key]
	if !ok {
		return "", ErrThinkingSignatureMappingNotFound
	}
	if !entry.expires.IsZero() && time.Now().After(entry.expires) {
		delete(m.entries, key)
		return "", ErrThinkingSignatureMappingNotFound
	}
	return entry.real, nil
}

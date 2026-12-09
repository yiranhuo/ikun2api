//go:build unit

package service

import (
	"strings"
	"testing"
	"time"
)

// thinkingSignatureMintFixture 造一个只挂铸币厂、不碰数据库的网关服务。
func newThinkingSignatureMintFixture() *GatewayService {
	return &GatewayService{}
}

// TestThinkingSignatureMintFor_DisabledIsFreeAndFalse 是热路径最重要的一条：
// 没有任何账号被勾成铸签源时，取签必须立刻返回 false，且不留下任何状态。
func TestThinkingSignatureMintFor_DisabledIsFreeAndFalse(t *testing.T) {
	svc := newThinkingSignatureMintFixture()
	if sig, ok := svc.thinkingSignatureMintFor("claude-opus-4-8"); ok || sig != "" {
		t.Fatalf("no source accounts: want (\"\", false), got (%q, %v)", sig, ok)
	}
	minter := svc.thinkingSignatureMinter()
	if minter == nil {
		t.Fatal("minter should be created lazily")
	}
	minter.mu.Lock()
	defer minter.mu.Unlock()
	if len(minter.entries) != 0 {
		t.Fatalf("no source accounts must not mint anything, got %d entries", len(minter.entries))
	}
	if len(minter.inflight) != 0 {
		t.Fatalf("no source accounts must not start a mint, got %d inflight", len(minter.inflight))
	}
}

// TestThinkingSignatureMintFor_EmptyModelIsFalse 空模型名不该触发任何铸造。
func TestThinkingSignatureMintFor_EmptyModelIsFalse(t *testing.T) {
	svc := newThinkingSignatureMintFixture()
	if sig, ok := svc.thinkingSignatureMintFor("   "); ok || sig != "" {
		t.Fatalf("empty model: want (\"\", false), got (%q, %v)", sig, ok)
	}
}

// TestThinkingSignatureMintEntry_UsableAndStale 固定缓存的时间语义。
//
// usable 决定「能不能下发」，stale 决定「要不要后台换新」—— 两者独立，
// 旧的还能用时要先顶着用，不能因为想换新就把签名收回。
func TestThinkingSignatureMintEntry_UsableAndStale(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name        string
		mintedAt    time.Time
		wantUsable  bool
		wantStale   bool
		description string
	}{
		{"刚刚铸好", now, true, false, "刚铸的签名可用且不需要换新"},
		{"超过软阈值", now.Add(-thinkingSignatureMintRefreshAfter - time.Second), true, true, "还在 TTL 内但要后台换新"},
		{"刚好过期", now.Add(-thinkingSignatureMintCacheTTL - time.Second), false, true, "超过 TTL 不可用，且要换新"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entry := &thinkingSignatureMintEntry{
				signature: "sig",
				cipherLen: 128,
				mintedAt:  c.mintedAt,
				sourceID:  1033,
			}
			if got := entry.usable(now); got != c.wantUsable {
				t.Fatalf("%s: usable=%v want %v", c.description, got, c.wantUsable)
			}
			if got := entry.stale(now); got != c.wantStale {
				t.Fatalf("%s: stale=%v want %v", c.description, got, c.wantStale)
			}
		})
	}
}

// TestThinkingSignatureMint_NoSignatureNoDelivery 保证契约：没铸出来就不能编。
func TestThinkingSignatureMint_NoSignatureNoDelivery(t *testing.T) {
	entry := &thinkingSignatureMintEntry{cipherLen: 0}
	if entry.signature != "" {
		t.Fatal("zero value entry must not carry a signature")
	}
	if entry.usable(time.Now()) {
		t.Fatal("entry without signature must never be usable")
	}
}

// TestThinkingSignatureMintCoolDown_SkipsSource 冷却中的源不该被再次选中。
func TestThinkingSignatureMintCoolDown_SkipsSource(t *testing.T) {
	svc := newThinkingSignatureMintFixture()
	minter := svc.thinkingSignatureMinter()
	minter.mu.Lock()
	minter.cooldown[1033] = time.Now().Add(time.Minute)
	minter.mu.Unlock()

	if !svc.thinkingSignatureMintCoolingDown(1033) {
		t.Fatal("account in cooldown must report cooling down")
	}
	if svc.thinkingSignatureMintCoolingDown(2001) {
		t.Fatal("unknown account must not report cooling down")
	}

	svc.thinkingSignatureMintCoolDown(2001)
	if !svc.thinkingSignatureMintCoolingDown(2001) {
		t.Fatal("coolDown must mark the account")
	}

	// 冷却到期后自动放行，不需要任何人来清理。
	minter.mu.Lock()
	minter.cooldown[2002] = time.Now().Add(-time.Second)
	minter.mu.Unlock()
	if svc.thinkingSignatureMintCoolingDown(2002) {
		t.Fatal("expired cooldown must release the account")
	}
}

// TestThinkingSignatureMintSources_NoRepoIsNil 没有仓储时不能 panic。
func TestThinkingSignatureMintSources_NoRepoIsNil(t *testing.T) {
	svc := newThinkingSignatureMintFixture()
	if got := svc.thinkingSignatureMintSources(); len(got) != 0 {
		t.Fatalf("no repo: want empty pool, got %d", len(got))
	}
	if got := svc.thinkingSignatureMintSourceCount(); got != 0 {
		t.Fatalf("no repo: want count 0, got %d", got)
	}
}

// TestThinkingSignatureMintSource_QueryFiltersByExtra 只有显式打开开关的账号能进池。
func TestThinkingSignatureMintSource_QueryFiltersByExtra(t *testing.T) {
	cases := []struct {
		name   string
		extra  map[string]any
		status string
		want   bool
	}{
		{"开关打开", map[string]any{"thinking_signature_mint": true}, "active", true},
		{"开关关闭", map[string]any{}, "active", false},
		{"开关是字符串", map[string]any{"thinking_signature_mint": "true"}, "active", false},
		{"开关是 false", map[string]any{"thinking_signature_mint": false}, "active", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			account := &Account{
				Platform: PlatformAnthropic,
				Type:     AccountTypeAPIKey,
				Status:   c.status,
				Extra:    c.extra,
			}
			if got := account.IsThinkingSignatureMintEnabled(); got != c.want {
				t.Fatalf("IsThinkingSignatureMintEnabled()=%v want %v", got, c.want)
			}
		})
	}
}

// TestThinkingSignatureMintSource_RequiresAnthropicAPIKey 别的平台/类型一律不入池。
func TestThinkingSignatureMintSource_RequiresAnthropicAPIKey(t *testing.T) {
	for _, account := range []*Account{
		nil,
		{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{"thinking_signature_mint": true}},
		{Platform: PlatformAnthropic, Type: AccountTypeOAuth, Extra: map[string]any{"thinking_signature_mint": true}},
	} {
		if account != nil && account.IsThinkingSignatureMintEnabled() {
			t.Fatalf("account %+v must not be a mint source", account)
		}
	}
}

// TestThinkingSignatureMint_ExtraKeyIsStable 开关键名是落库契约，改了就丢配置。
func TestThinkingSignatureMint_ExtraKeyIsStable(t *testing.T) {
	if !strings.EqualFold(thinkingSignatureMintExtraKey, "thinking_signature_mint") {
		t.Fatalf("extra key changed: %q", thinkingSignatureMintExtraKey)
	}
}

// TestAppendMintEntry_CapsPool 池子不会无限长，且总是保留最新铸的几枚。
func TestAppendMintEntry_CapsPool(t *testing.T) {
	var pool []*thinkingSignatureMintEntry
	for i := 0; i < 5; i++ {
		pool = appendMintEntry(pool, &thinkingSignatureMintEntry{
			signature: string(rune('a' + i)),
			mintedAt:  time.Now(),
		}, 3)
	}
	if len(pool) != 3 {
		t.Fatalf("pool size = %d, want 3", len(pool))
	}
	// 最新的三枚：c d e
	for i, want := range []string{"c", "d", "e"} {
		if pool[i].signature != want {
			t.Fatalf("pool[%d] = %q, want %q", i, pool[i].signature, want)
		}
	}
	if got := appendMintEntry(pool, nil, 3); len(got) != 3 {
		t.Fatalf("nil entry must not grow the pool, got %d", len(got))
	}
}

// TestThinkingSignatureMintFor_RotatesWithinPool 相邻两次取签不能是同一枚。
//
// 同一响应里多个 thinking 块共用一枚签名虽然上游接受，但真实上游是
// 每块一枚独立签名 —— 轮换是「看起来像真的」的必要条件之一。
func TestThinkingSignatureMintFor_RotatesWithinPool(t *testing.T) {
	svc := newThinkingSignatureMintFixture()
	minter := svc.thinkingSignatureMinter()
	now := time.Now()
	minter.mu.Lock()
	minter.entries["claude-opus-4-8"] = []*thinkingSignatureMintEntry{
		{signature: "sig-a", mintedAt: now},
		{signature: "sig-b", mintedAt: now},
		{signature: "sig-c", mintedAt: now},
	}
	minter.cursor["claude-opus-4-8"] = 0
	minter.poolAt = now
	minter.pool = []Account{{ID: 1033}}
	minter.mu.Unlock()

	seen := make(map[string]bool)
	for i := 0; i < 3; i++ {
		sig, ok := svc.thinkingSignatureMintFor("claude-opus-4-8")
		if !ok || sig == "" {
			t.Fatalf("round %d: want a signature, got (%q, %v)", i, sig, ok)
		}
		if seen[sig] {
			t.Fatalf("round %d: signature %q repeated before the pool wrapped", i, sig)
		}
		seen[sig] = true
	}
}

// TestThinkingSignatureMintFor_ExpiredPoolFallsBack 池里全是过期签名时必须回落。
func TestThinkingSignatureMintFor_ExpiredPoolFallsBack(t *testing.T) {
	svc := newThinkingSignatureMintFixture()
	minter := svc.thinkingSignatureMinter()
	stale := time.Now().Add(-thinkingSignatureMintCacheTTL - time.Minute)
	minter.mu.Lock()
	minter.entries["claude-opus-4-8"] = []*thinkingSignatureMintEntry{
		{signature: "sig-old", mintedAt: stale},
	}
	minter.poolAt = time.Now()
	minter.pool = []Account{{ID: 1033}}
	minter.mu.Unlock()

	if sig, ok := svc.thinkingSignatureMintFor("claude-opus-4-8"); ok || sig != "" {
		t.Fatalf("expired signature must not be delivered, got (%q, %v)", sig, ok)
	}
}

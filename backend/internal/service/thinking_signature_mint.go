package service

// 签名铸币厂：用「有真实时签名的上游账号」现场铸一枚真签名，替换掉本地
// HMAC 假签名，让客户端拿到的签名具备上游可验证性。
//
// 为什么可行（实测结论，2026-12-09）
// ----------------------------------
// 1. 上游校验签名时，是把签名解出来复原思考内容，再和请求里的 thinking 正文
//    比对「是否同一段思考」。我们实测：把正文换成占位文本、只保留别人铸的签名，
//    模型仍能答出签名里那段思考的结论 —— 说明服务器用的是签名里的密文，
//    客户端明文只是给人看的。
// 2. 更关键：**签名不绑正文**。同一枚签名配上完全不同的 thinking 明文，
//    四家上游（motoapi / nocf / 自家网关 / antnext）全部 200；跨 5 个模型也 200。
// 3. 签名不过期，实测 29 分钟后仍可用；同一枚签名连打 24 次全 200。
//
// 所以本文件做的事很简单：缓存几枚真签名，出方向换签时优先用它们；
// 拿不到就退回原来的本地密钥签名 —— 行为与未开启时完全一致。
//
// 为什么不能同步等
// ----------------
// 铸一枚签名实测要 3.9 秒（out≈99 tokens）。请求路径上等 4 秒等于把首字延迟
// 拉长一倍，这是不可接受的。所以分成两半：
//   - 取签：只查内存缓存，零延迟。命中就用，不命中立刻回落本地签名。
//   - 铸签：后台 goroutine 异步做，受 mintTimeout（默认 3 秒）约束，
//     失败就把该源账号冷却一段时间再换下一个。
// 这样客户端永远感觉不到铸造的存在 —— 要么用上缓存里的真签，要么和以前一样。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/claude"
	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const (
	// thinkingSignatureMintExtraKey 是账号级开关：该账号可作为「铸签源」。
	// 默认关闭 —— 只有显式打开才会被拿来发铸签请求。
	thinkingSignatureMintExtraKey = "thinking_signature_mint"

	// thinkingSignatureMintTimeout 是单次铸签网络请求的硬上限。
	//
	// 这个数字**不是**客户端等待时间 —— 铸签全程在后台 goroutine 里跑，
	// 请求路径上一秒都不等（取签只查内存）。实测一次铸签 4~5 秒
	// （上游 out≈104 tokens，think≈60 tokens），给 3 秒会把正常铸签也砍掉，
	// 所以这里留 10 秒；真超时就冷却该账号换下一个源，客户端仍用本地签名。
	thinkingSignatureMintTimeout = 10 * time.Second

	// thinkingSignatureMintCacheTTL 是缓存里真签名的存活时间。
	// 实测签名 29 分钟后仍有效，这里留足余量但不无限缓存。
	thinkingSignatureMintCacheTTL = 15 * time.Minute

	// thinkingSignatureMintRefreshAfter 是「该重新铸一枚了」的软阈值。
	// 到点后仍可用，只是在后台悄悄换新，避免上游哪天收紧。
	thinkingSignatureMintRefreshAfter = 8 * time.Minute

	// thinkingSignatureMintPoolSize 是每个模型在缓存里保留的签名枚数。
	//
	// 为什么不止缓存一枚：一条响应里若有多个 thinking 块（或同一轮里连续
	// 几次请求），全都下发同一枚签名虽然实测上游接受（重复签名不报错），
	// 但「签名分布」本身是可被观察的特征 —— 真实上游每个块一枚独立签名。
	// 缓存几枚轮换下发，既不需要每块都现铸，也不会露出常量签名。
	thinkingSignatureMintPoolSize = 3

	// thinkingSignatureMintAccountCooldown 是铸签失败后该账号的冷却时间。
	thinkingSignatureMintAccountCooldown = 60 * time.Second

	// thinkingSignatureMintFailBackoff 是整轮铸签失败后的重试间隔。
	//
	// 所有源账号都在冷却、或全部报错时，热路径会一直判定「需要铸造」。
	// 没有这道退避，每个 thinking 块都会起一个 goroutine 并查一次全平台账号
	// （ListByPlatform 没有分页上限），等于把上游的错误放大成自家数据库的压力。
	thinkingSignatureMintFailBackoff = 30 * time.Second

	// thinkingSignatureMintPoolTTL 是「哪些账号开了开关」的缓存时间。
	// 面板改完最多等这么久生效，避免每个请求都查库。
	thinkingSignatureMintPoolTTL = 30 * time.Second

	// thinkingSignatureMintPrompt 是铸签用的最小成本提示词。
	// 必须能稳定触发思考，否则上游不吐 signature_delta；
	// "hi" / "2+2" 这类实测 think=0，拿不到签名。
	thinkingSignatureMintPrompt = "Explain why 63*78=4914. Give one sentence of reasoning, then the answer."

	// thinkingSignatureMintMaxTokens 是铸签请求的 max_tokens。
	// 给太小会跳过思考，给太大浪费额度；1600 实测稳定产出 thinking 块。
	thinkingSignatureMintMaxTokens = 1600
)

var (
	// errThinkingSignatureMintUnavailable 表示当前没有可用真签（未开开关 / 全部冷却 / 尚未铸成）。
	errThinkingSignatureMintUnavailable = errors.New("thinking signature mint: no real signature available")
)

// thinkingSignatureMintEntry 是缓存里的一枚真签名。
type thinkingSignatureMintEntry struct {
	signature string
	cipherLen int
	mintedAt  time.Time
	sourceID  int64
	source    string
}

// usable 判断这枚签名还能不能用。
func (e *thinkingSignatureMintEntry) usable(now time.Time) bool {
	if e == nil || e.signature == "" {
		return false
	}
	return now.Sub(e.mintedAt) < thinkingSignatureMintCacheTTL
}

// stale 判断是否需要后台换新。
func (e *thinkingSignatureMintEntry) stale(now time.Time) bool {
	if e == nil {
		return true
	}
	return now.Sub(e.mintedAt) >= thinkingSignatureMintRefreshAfter
}

// thinkingSignatureMinter 是进程级单例：缓存真签名、异步铸造、管源账号冷却。
//
// 并发模型：一把读写锁护住 entries / inflight / cooldown / pool 四张表。
// 铸签全程在锁外做（网络请求），只在开始前抢 inflight 名额、结束后写回结果。
type thinkingSignatureMinter struct {
	mu             sync.Mutex
	entries        map[string][]*thinkingSignatureMintEntry // key = 模型名，环形池
	cursor         map[string]int                           // key = 模型名，轮换指针
	lastFail       time.Time                                // 上一轮铸签彻底失败的时刻（全局，不分模型）
	inflight       map[string]struct{}                      // key = 模型名
	cooldown       map[int64]time.Time                      // 账号 ID → 解禁时刻
	pool           []Account
	poolAt         time.Time
	poolRefreshing bool
}

func newThinkingSignatureMinter() *thinkingSignatureMinter {
	return &thinkingSignatureMinter{
		entries:  make(map[string][]*thinkingSignatureMintEntry),
		cursor:   make(map[string]int),
		inflight: make(map[string]struct{}),
		cooldown: make(map[int64]time.Time),
	}
}

// gatewayThinkingSignatureMinter 是进程级单例。
//
// 必须是包级而不是 GatewayService 的字段：一个请求要铸一次签，而
// GatewayService 在某些调用路径上是逐请求构造的 —— 挂在实例上会导致
// 每次请求都是空池、每次都要重新等铸签，池化彻底失效（踩过）。
var gatewayThinkingSignatureMinter = newThinkingSignatureMinter()

// thinkingSignatureMinter 取铸币厂单例。
func (s *GatewayService) thinkingSignatureMinter() *thinkingSignatureMinter {
	if s == nil {
		return nil
	}
	return gatewayThinkingSignatureMinter
}

// thinkingSignatureMintFor 取一枚可用的真签名。
//
// 返回 ok=false 时调用方必须回落到本地密钥签名 —— 这是本功能唯一的契约，
// 不允许出现「既没有真签也没有本地签」的空档。
//
// 每次调用在池内轮换取一枚，所以同一条响应里的多个 thinking 块不会拿到
// 同一枚签名（真实上游每块一枚独立签名，这是个可被观察的特征）。
func (s *GatewayService) thinkingSignatureMintFor(model string) (string, bool) {
	minter := s.thinkingSignatureMinter()
	if minter == nil {
		return "", false
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", false
	}
	// 快速短路：没有任何账号被选作铸签源时直接返回。
	// 这是绝大多数用户的状态（功能默认关闭），热路径必须零成本。
	// 注意这里调 sources 而不是 sourceCount：前者在缓存过期时会顺手在后台
	// 起一次刷新，后者只读长度 —— 只用 count 的话进程刚起来那会儿池子永远是
	// 空的，刷新也就永远不会被触发。
	if len(s.thinkingSignatureMintSources()) == 0 {
		return "", false
	}
	now := time.Now()
	minter.mu.Lock()
	pool := minter.entries[model]
	usableIdx := -1
	needMint := len(pool) < thinkingSignatureMintPoolSize
	for i := range pool {
		if !pool[i].usable(now) {
			needMint = true
			continue
		}
		if pool[i].stale(now) {
			needMint = true
		}
		usableIdx = i
	}
	var picked string
	if usableIdx >= 0 {
		// 轮换指针：从头往后走，走到底再回绕，保证相邻两次拿到的不是同一枚。
		cursor := minter.cursor[model]
		index := (cursor + 1) % len(pool)
		if !pool[index].usable(now) {
			index = usableIdx
		}
		minter.cursor[model] = index
		picked = pool[index].signature
	}
	minter.mu.Unlock()

	// 需要铸造：绝不阻塞调用方，扔后台。
	// 刚整体失败过就先等一会儿，别让每个 thinking 块都去戳一次上游和数据库。
	if needMint && !minter.failBackingOff(now) {
		s.thinkingSignatureMintAsync(model)
	}
	return picked, picked != ""
}

// failBackingOff 判断是否还在上一轮失败的退避窗口内。
func (m *thinkingSignatureMinter) failBackingOff(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lastFail.IsZero() {
		return false
	}
	return now.Sub(m.lastFail) < thinkingSignatureMintFailBackoff
}

// appendMintEntry 把新铸的签名放进环形池：保留最新的 size 枚。
//
// 旧签名到期自然被 usable() 挡掉，这里只做「池子别无限长」的裁剪，
// 顺便保证热的那几枚永远是最新铸的（上游策略收紧时先受影响的是老签）。
func appendMintEntry(pool []*thinkingSignatureMintEntry, entry *thinkingSignatureMintEntry, size int) []*thinkingSignatureMintEntry {
	if entry == nil {
		return pool
	}
	out := append(pool, entry)
	if size <= 0 {
		size = 1
	}
	if len(out) > size {
		out = out[len(out)-size:]
	}
	return out
}

// thinkingSignatureMintAsync 在后台为某个模型铸一枚签名。
//
// 一个模型同时只允许一个铸签在飞；重复调用直接返回，避免热路径把上游打爆。
func (s *GatewayService) thinkingSignatureMintAsync(model string) {
	minter := s.thinkingSignatureMinter()
	if minter == nil {
		return
	}
	minter.mu.Lock()
	if _, busy := minter.inflight[model]; busy {
		minter.mu.Unlock()
		return
	}
	minter.inflight[model] = struct{}{}
	minter.mu.Unlock()

	go func() {
		// cancel 必须 defer 在 goroutine **内部**：写在外面时 goroutine
		// 启动的瞬间外层就返回并 cancel，铸签请求拿到的必然是
		// context canceled —— 池子永远空，而且日志上一点痕迹都没有。
		base, cancel := context.WithTimeout(context.Background(), thinkingSignatureMintTimeout)
		defer cancel()
		defer func() {
			minter.mu.Lock()
			delete(minter.inflight, model)
			minter.mu.Unlock()
		}()
		entry, err := s.thinkingSignatureMintOnce(base, model)
		if err != nil {
			minter.mu.Lock()
			minter.lastFail = time.Now()
			minter.mu.Unlock()
			logger.L().With(zap.String("component", "service.gateway"), zap.String("model", model), zap.String("error", err.Error())).
				Warn("thinking signature mint failed, fallback stays on local key")
			return
		}
		minter.mu.Lock()
		minter.entries[model] = appendMintEntry(minter.entries[model], entry, thinkingSignatureMintPoolSize)
		minter.lastFail = time.Time{}
		minter.mu.Unlock()
		logger.L().With(
			zap.String("component", "service.gateway"),
			zap.String("model", model),
			zap.Int64("source_account", entry.sourceID),
			zap.String("source", entry.source),
			zap.Int("cipher_len", entry.cipherLen),
		).Info("thinking signature minted from upstream source account")
	}()
}

// thinkingSignatureMintOnce 真实发一次铸签请求。
//
// 请求形态刻意做得最小：单轮 user 消息 + adaptive thinking + 小 max_tokens。
// 不传 system、不传 tools —— 上游对这类请求的校验路径最短，也最不容易被
// 内容审核拦（实测带复杂上下文反而更容易吃到 ToS 拦截）。
func (s *GatewayService) thinkingSignatureMintOnce(ctx context.Context, model string) (*thinkingSignatureMintEntry, error) {
	accounts := s.thinkingSignatureMintQuerySources()
	if len(accounts) == 0 {
		return nil, errThinkingSignatureMintUnavailable
	}
	var lastErr error
	for i := range accounts {
		account := &accounts[i]
		if s.thinkingSignatureMintCoolingDown(account.ID) {
			continue
		}
		entry, err := s.thinkingSignatureMintFromAccount(ctx, account, model)
		if err != nil {
			lastErr = err
			s.thinkingSignatureMintCoolDown(account.ID)
			continue
		}
		return entry, nil
	}
	if lastErr == nil {
		lastErr = errThinkingSignatureMintUnavailable
	}
	return nil, lastErr
}

// thinkingSignatureMintSources 返回当前允许作为铸签源的账号（读缓存，绝不阻塞）。
//
// 缓存最多 30 秒：面板改完开关后最迟这么久生效，避免每个 thinking 块都查一次库。
// 缓存过期时**在后台**刷新，本次调用仍返回旧值 —— 热路径上不能出现任何 IO。
func (s *GatewayService) thinkingSignatureMintSources() []Account {
	minter := s.thinkingSignatureMinter()
	if minter == nil {
		return nil
	}
	minter.mu.Lock()
	pool := minter.pool
	fresh := !minter.poolAt.IsZero() && time.Since(minter.poolAt) < thinkingSignatureMintPoolTTL
	refreshing := minter.poolRefreshing
	if !fresh && !refreshing {
		minter.poolRefreshing = true
	}
	minter.mu.Unlock()

	if !fresh && !refreshing {
		go func() {
			accounts := s.thinkingSignatureMintQuerySources()
			minter.mu.Lock()
			minter.pool = accounts
			minter.poolAt = time.Now()
			minter.poolRefreshing = false
			minter.mu.Unlock()
		}()
	}
	return pool
}

// thinkingSignatureMintQuerySources 真正查库，只允许在后台调用。
func (s *GatewayService) thinkingSignatureMintQuerySources() []Account {
	if s.accountRepo == nil {
		return nil
	}
	// 按平台拉 active 账号再在内存里筛 extra，而不是走 extra 的 JSONB 条件查询：
	// 布尔值在 sqljson.ValueEQ 上的行为依赖方言，踩过一次不值得再踩。
	accounts, err := s.accountRepo.ListByPlatform(context.Background(), PlatformAnthropic)
	if err != nil {
		logger.L().With(zap.String("component", "service.gateway"), zap.String("error", err.Error())).
			Warn("thinking signature mint: list source accounts failed")
		return nil
	}
	out := make([]Account, 0, len(accounts))
	for i := range accounts {
		account := accounts[i]
		if !account.IsThinkingSignatureMintEnabled() {
			continue
		}
		if !account.IsSchedulable() {
			continue
		}
		out = append(out, account)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	return out
}

// thinkingSignatureMintSourceCount 返回当前可用铸签源数量（走 30 秒缓存）。
// 只用于「有没有必要继续」的快速判断，不做精确性承诺。
//
// 只读 minter 里的缓存长度，不碰仓储、不触后台刷新 —— 热路径每来一个
// thinking 块就要调一次，这里必须是最便宜的一步。
func (s *GatewayService) thinkingSignatureMintSourceCount() int {
	minter := s.thinkingSignatureMinter()
	if minter == nil {
		return 0
	}
	minter.mu.Lock()
	defer minter.mu.Unlock()
	return len(minter.pool)
}

// thinkingSignatureMintCoolingDown 判断某个源账号是否还在冷却。
func (s *GatewayService) thinkingSignatureMintCoolingDown(accountID int64) bool {
	minter := s.thinkingSignatureMinter()
	if minter == nil || accountID <= 0 {
		return false
	}
	minter.mu.Lock()
	defer minter.mu.Unlock()
	until, ok := minter.cooldown[accountID]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(minter.cooldown, accountID)
		return false
	}
	return true
}

// thinkingSignatureMintCoolDown 让某个源账号冷静一会儿。
func (s *GatewayService) thinkingSignatureMintCoolDown(accountID int64) {
	minter := s.thinkingSignatureMinter()
	if minter == nil || accountID <= 0 {
		return
	}
	minter.mu.Lock()
	minter.cooldown[accountID] = time.Now().Add(thinkingSignatureMintAccountCooldown)
	minter.mu.Unlock()
}

// thinkingSignatureMintFromAccount 用指定账号铸一枚签名。
//
// 这里刻意不复用 buildUpstreamRequest：那条路径带指纹伪装、beta 协商、
// 隐私裁剪、模型映射等一大堆与铸签无关的东西，任何一环出问题都会让铸签
// 变成随机失败。铸签只需要「一个能返回 thinking 块的最简请求」。
func (s *GatewayService) thinkingSignatureMintFromAccount(ctx context.Context, account *Account, model string) (*thinkingSignatureMintEntry, error) {
	if s.httpUpstream == nil {
		return nil, errors.New("thinking signature mint: http upstream not configured")
	}
	if account == nil {
		return nil, errors.New("thinking signature mint: account is required")
	}
	// 走 GetAccessToken 而不是 GetTypeSafeAPIKey：后者的 IsTypeSafe() 只认
	// PlatformTypeSafe，Anthropic 账号会恒返回空串。GetAccessToken 是主转发
	// 路径共用的取凭据入口，apikey / oauth / setup-token 一视同仁。
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("thinking signature mint: resolve credential: %w", err)
	}
	if tokenType != "apikey" {
		return nil, fmt.Errorf("thinking signature mint: unsupported credential type %q", tokenType)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("thinking signature mint: account has no api key")
	}
	baseURL := getAnthropicGatewayBaseURL(account)
	if baseURL == "" {
		return nil, errors.New("thinking signature mint: account has no base url")
	}
	targetURL := buildAnthropicMessagesURL(baseURL)

	payload := map[string]any{
		"model":      model,
		"max_tokens": thinkingSignatureMintMaxTokens,
		"thinking": map[string]any{
			"type":    "adaptive",
			"display": "summarized",
		},
		"messages": []map[string]any{
			{"role": "user", "content": thinkingSignatureMintPrompt},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("thinking signature mint: encode body: %w", err)
	}

	mintCtx, cancel := context.WithTimeout(ctx, thinkingSignatureMintTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(mintCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("thinking signature mint: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	setAnthropicAPIKeyAuthHeader(req.Header, account, token, baseURL)
	// 铸签请求必须装成 Claude Code，否则部分上游会按「未知客户端」拦。
	req.Header.Set("User-Agent", claude.DefaultUserAgent())
	account.ApplyHeaderOverrides(mintCtx, req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxyURL, account.ID, account.Concurrency)
	if err != nil {
		return nil, fmt.Errorf("thinking signature mint: transport: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, fmt.Errorf("thinking signature mint: read body: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("thinking signature mint: upstream %d: %s", resp.StatusCode, truncateForLog(respBody, 200))
	}

	signature := ""
	for _, block := range gjson.GetBytes(respBody, "content").Array() {
		if block.Get("type").String() != "thinking" {
			continue
		}
		if sig := strings.TrimSpace(block.Get("signature").String()); sig != "" {
			signature = sig
			break
		}
	}
	if signature == "" {
		return nil, errors.New("thinking signature mint: upstream returned no thinking signature")
	}

	cipherLen := 0
	if decoded, decodeErr := DecodeThinkingSignature(signature); decodeErr == nil {
		cipherLen = decoded.CipherLen
	}
	return &thinkingSignatureMintEntry{
		signature: signature,
		cipherLen: cipherLen,
		mintedAt:  time.Now(),
		sourceID:  account.ID,
		source:    account.Name,
	}, nil
}

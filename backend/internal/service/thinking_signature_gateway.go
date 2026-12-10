package service

// 签名换发网关层：把真假签名在进出两个方向上互相替换。
//
// 出方向（上游 → 客户端）
// ----------------------
// 上游吐出的 signature_delta 是「真签名 S1」。我们把它扣下，改发自己签的
// 假签名 F1，并把 F1 → S1 记进映射表。客户端只看得到 F1。
//
// 入方向（客户端 → 上游）
// ----------------------
// 客户端把带 F1 的历史发回来时，用映射表换回 S1，一个字节都不改地上送。
// 真签名动一个字节上游就不认（回旋镖），所以这里只做整串替换，不做任何修饰。
//
// 为什么流式要扣下 signature_delta 再补发
// --------------------------------------
// 上游的签名是分片到达的，但官方真实流量里 signature_delta 基本只有 1 个事件、
// 一次给全（实测 sig_deltas=1）。我们没法在分片中途改写，只能先攒够再补一个。
// 补发的时机放在 content_block_stop 之前，顺序与官方一致：
// thinking_delta… → signature_delta → content_block_stop。

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// thinkingSignatureRewriteState 是单个流式请求内的换签状态机。
// 非流式请求不需要它，直接整体改写 JSON。
type thinkingSignatureRewriteState struct {
	engine      *ThinkingSignatureEngine
	model       string
	ttl         time.Duration
	keepMapping bool
	store       ThinkingSignatureMappingStore
	ctx         context.Context
	blocks      map[int]*thinkingSignatureBlockState
	// mint 是本条请求的铸签源（面板上勾了「签名替换」的账号现场铸的真签）。
	// 为 nil 表示未启用，或当前没有可用真签 —— 两种情况下都退回本地密钥签名。
	mint func(model string) (string, bool)
	// pendingSignature 是本轮 content_block_stop 之前要补发的假签名；
	// 由调用方在写出 stop 事件前先发它。
	pendingSignature string
	pendingIndex     int64
}

type thinkingSignatureBlockState struct {
	isThinking bool
	thinking   strings.Builder
	signature  strings.Builder
	suppressed int
	emitted    bool
}

// newThinkingSignatureRewriteState 按当前设置构造状态机；未开启换签时返回 nil，
// 调用方据此走原来的直通逻辑（行为与未打补丁完全一致）。
func (s *GatewayService) newThinkingSignatureRewriteState(ctx context.Context, clientModel string) *thinkingSignatureRewriteState {
	if s == nil || s.settingService == nil {
		return nil
	}
	settings := s.settingService.GetThinkingSignatureEngineSettings(ctx)
	if !settings.Enabled || settings.Mode != ThinkingSignatureModeRewrite {
		return nil
	}
	// 分组范围在这里判定，而不是只在 thinkingSignatureRewriteActive 里判：
	// newThinkingSignatureRewriteState 是流式/非流式/原生三条出方向路径的公共构造
	// 入口，判定放在这里才能一次覆盖全部三条。未显式打开全部分组且名单为空时
	// 该函数返回 false——即「没配 = 不换签」。
	if !thinkingSignatureGroupAllowed(ctx, settings.AllGroups, settings.GroupIDs) {
		return nil
	}
	secret := s.thinkingSigRuntime.effectiveSecret(settings.Secret)
	engine := s.thinkingSigRuntime.engineFor(secret)
	model := strings.TrimSpace(clientModel)
	if model == "" {
		return nil
	}
	ttl := time.Duration(settings.MappingTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = thinkingSignatureDefaultMappingTTL
	}
	return &thinkingSignatureRewriteState{
		engine:      engine,
		model:       model,
		ttl:         ttl,
		keepMapping: settings.KeepUpstreamMapping,
		store:       s.thinkingSignatureStore(),
		ctx:         ctx,
		blocks:      make(map[int]*thinkingSignatureBlockState),
		mint:        s.thinkingSignatureMintFor,
	}
}

// thinkingSignatureStore 取映射表实现；cache 不提供该能力时用进程内表兜底。
func (s *GatewayService) thinkingSignatureStore() ThinkingSignatureMappingStore {
	if s != nil && s.cache != nil {
		if store, ok := s.cache.(GatewayThinkingSignatureMappingCache); ok {
			return &cacheThinkingSignatureStore{cache: store}
		}
	}
	s.thinkingSigMemoryOnce.Do(func() {
		if s.thinkingSigMemory == nil {
			s.thinkingSigMemory = NewMemoryThinkingSignatureMappingStore()
		}
	})
	return s.thinkingSigMemory
}

// cacheThinkingSignatureStore 把可选能力接口适配成 ThinkingSignatureMappingStore。
type cacheThinkingSignatureStore struct {
	cache GatewayThinkingSignatureMappingCache
}

func (c *cacheThinkingSignatureStore) SetThinkingSignatureMapping(ctx context.Context, fake, real string, ttl time.Duration) error {
	return c.cache.SetThinkingSignatureMapping(ctx, fake, real, ttl)
}

func (c *cacheThinkingSignatureStore) GetThinkingSignatureMapping(ctx context.Context, fake string) (string, error) {
	return c.cache.GetThinkingSignatureMapping(ctx, fake)
}

func (st *thinkingSignatureRewriteState) blockState(index int64) *thinkingSignatureBlockState {
	idx := int(index)
	if st.blocks == nil {
		st.blocks = make(map[int]*thinkingSignatureBlockState)
	}
	state, ok := st.blocks[idx]
	if !ok {
		state = &thinkingSignatureBlockState{}
		st.blocks[idx] = state
	}
	return state
}

// transformStreamEvent 改写一个完整的 SSE 事件。
// 返回 drop=true 表示这个事件不要下发给客户端。
func (st *thinkingSignatureRewriteState) transformStreamEvent(data string) (string, bool) {
	if st == nil || data == "" {
		return data, false
	}
	eventType := gjson.Get(data, "type").String()
	switch eventType {
	case "content_block_start":
		index := gjson.Get(data, "index").Int()
		state := st.blockState(index)
		state.isThinking = gjson.Get(data, "content_block.type").String() == "thinking"
		if state.isThinking {
			// 上游 filler 里可能带着真签名，一律清空，改成我们自己的。
			signature := gjson.Get(data, "content_block.signature").String()
			state.signature.Reset()
			if signature != "" {
				state.signature.WriteString(signature)
			}
			if updated, err := sjson.Delete(data, "content_block.signature"); err == nil {
				data = updated
			}
		}
		return data, false

	case "content_block_delta":
		index := gjson.Get(data, "index").Int()
		state := st.blockState(index)
		deltaType := gjson.Get(data, "delta.type").String()
		switch deltaType {
		case "thinking_delta":
			state.thinking.WriteString(gjson.Get(data, "delta.thinking").String())
			return data, false
		case "signature_delta":
			// 扣下真签名，不下发；等 content_block_stop 时补一个假签名。
			state.signature.WriteString(gjson.Get(data, "delta.signature").String())
			state.suppressed++
			return data, true
		}
		return data, false

	case "content_block_stop":
		index := gjson.Get(data, "index").Int()
		state := st.blockState(index)
		if !state.isThinking || state.suppressed == 0 && state.signature.Len() == 0 {
			// 没有真签名可换时保持原样，不凭空造签名——上游没给就是没给。
			return data, false
		}
		fake, ok := st.buildFakeSignature(state)
		if !ok {
			return data, false
		}
		// 先补签名事件，再让 content_block_stop 正常下发。
		// 这一步拆成两条事件写出，由调用方负责顺序，所以这里把签名塞进
		// 返回体的特殊字段里，由 gateway 侧的 writeBlock 顺序处理。
		st.pendingSignature = fake
		st.pendingIndex = index
		return data, false
	}
	return data, false
}

// acceptMinted 判断铸签源返回的签名能不能直接下发。
//
// 唯一的否证是「这枚签名其实是我们自己签的」。这种情况出现在铸签源的
// base_url 指回本网关、或者集群里多台节点共用同一份 secret 的时候：
// 拿到的是我们自己的假签名，回放路径会把它判成「我们的签但映射表里没有」，
// 按 reject_unknown 直接 400。这种时候必须老实回落到本地新签一枚。
func (st *thinkingSignatureRewriteState) acceptMinted(signature string) bool {
	if signature == "" {
		return false
	}
	if st == nil || st.engine == nil {
		return true
	}
	return !st.engine.IsOursLenient(signature)
}

// buildFakeSignature 用上游真签名做模板生成本次下发的假签名。
// 密文长度取上游原样，保证字节规格与上游完全一致（判据会量长度）。
func (st *thinkingSignatureRewriteState) buildFakeSignature(state *thinkingSignatureBlockState) (string, bool) {
	if st == nil || st.engine == nil {
		return "", false
	}
	realSig := strings.TrimSpace(state.signature.String())
	cipherLen := 0
	if realSig != "" {
		if decoded, err := DecodeThinkingSignature(realSig); err == nil {
			cipherLen = decoded.CipherLen
		}
	}
	sig, err := st.engine.Generate(st.model, state.thinking.String(), cipherLen)
	if err != nil {
		return "", false
	}
	encoded := sig.Encoded
	minted := false
	// 签名替换：优先下发上游真签（由面板上勾选的铸签源现场铸出并缓存）。
	// 取不到时 encoded 保持本地密钥签名 —— 绝不出现「没有签名可下发」的空档。
	if st.mint != nil {
		if upstream, ok := st.mint(st.model); ok && st.acceptMinted(upstream) {
			encoded = upstream
			minted = true
		}
	}
	// 只有本地密钥签才进映射表。
	//
	// 铸签签是上游真签，本身就能被上游认可，回放时走 restoreThinkingSignatures
	// 的「不是我们的签 → 原样放行」分支即可。反过来把它当 key 记进表里会出事：
	// 铸签池只有 thinkingSignatureMintPoolSize 枚签名、几十分钟复用一个，
	// 于是同一枚签名会被不同用户的不同 thinking 正文反复覆盖映射值，
	// 客户端 A 带着自己的正文回放时就会撞上客户端 B 的正文摘要，
	// 被判 thinkingSignatureContentMismatch 当场 400。
	if st.keepMapping && st.store != nil && realSig != "" && !minted {
		// 记账失败也要下发——不记账只会让第二轮难堪，不给签名则是当场就错。
		_ = st.store.SetThinkingSignatureMapping(st.ctx, encoded, realSig, st.ttl)
	}
	state.emitted = true
	return encoded, true
}

// rewriteResponseThinkingSignatures 处理非流式响应（含「上游流式→下游同步」
// 那条聚合路径）。此时 body 已经是完整 message JSON，直接整块改写最简单，
// 也不需要像 SSE 那样维护逐事件状态机。
//
// 每条 thinking 块都会拿到一份新签的假签名，并把真签名记进映射表。
// 没签名的 thinking 块保持原样——上游没给就是没给，凭空造反而露馅。
func (s *GatewayService) rewriteResponseThinkingSignatures(ctx context.Context, body []byte, clientModel string) []byte {
	if s == nil || len(body) == 0 {
		return body
	}
	state := s.newThinkingSignatureRewriteState(ctx, clientModel)
	if state == nil {
		return body
	}
	return state.rewriteResponseBody(body)
}

// rewriteResponseBody 是 rewriteResponseThinkingSignatures 的纯改写部分，
// 拆出来是为了能直接对状态机做单测（不需要拼 SettingService）。
func (state *thinkingSignatureRewriteState) rewriteResponseBody(body []byte) []byte {
	if state == nil || state.engine == nil || len(body) == 0 {
		return body
	}
	content := gjson.GetBytes(body, "content")
	if !content.IsArray() {
		return body
	}
	out := body
	for index, block := range content.Array() {
		if block.Get("type").String() != "thinking" {
			continue
		}
		realSig := strings.TrimSpace(block.Get("signature").String())
		if realSig == "" {
			continue
		}
		cipherLen := 0
		if decoded, err := DecodeThinkingSignature(realSig); err == nil {
			cipherLen = decoded.CipherLen
		}
		sig, err := state.engine.Generate(state.model, block.Get("thinking").String(), cipherLen)
		if err != nil {
			continue
		}
		encoded := sig.Encoded
		// 签名替换：与流式路径同一条规则 —— 有真签用真签，没有就留在本地密钥签名。
		minted := false
		if state.mint != nil {
			if upstream, ok := state.mint(state.model); ok && state.acceptMinted(upstream) {
				encoded = upstream
				minted = true
			}
		}
		// 铸签签不进映射表，理由见 buildFakeSignature 里的长注释。
		if state.keepMapping && state.store != nil && !minted {
			// 映射值里额外绑定正文摘要与模型名，回放时据此判「正文被换 / 跨模型冒用」。
			binding := thinkingSignatureBinding{
				ThinkingSHA256: thinkingSignatureThinkingDigest(block.Get("thinking").String()),
				Model:          state.model,
			}
			_ = state.store.SetThinkingSignatureMapping(state.ctx, encoded, binding.encode(realSig), state.ttl)
		}
		next, setErr := sjson.SetBytes(out, fmt.Sprintf("content.%d.signature", index), encoded)
		if setErr != nil {
			continue
		}
		out = next
	}
	return out
}

// thinkingSignatureClientModel 确定换签时写进 meta 的模型名。
//
// 为什么不能只用 compositeClientModel：那个函数在「没有复合路由改写模型」时
// 直接返回 fallback（空串），而 newThinkingSignatureRewriteState 见到空模型名
// 就返回 nil —— 结果是非流式路径的换签一直静默失效，签名照旧透传上游。
// 这里按可信度依次回退：
//  1. 复合路由的公开模型名（有改写时才是真值）
//  2. 调用方显式传进来的请求模型（聚合路径有）
//  3. 响应体里的 model 字段（上游回填的，非流式路径唯一可用来源）
func thinkingSignatureClientModel(ctx context.Context, body []byte, fallback string) string {
	if model := strings.TrimSpace(compositeClientModel(ctx, "")); model != "" {
		return model
	}
	if model := strings.TrimSpace(fallback); model != "" {
		return model
	}
	return strings.TrimSpace(gjson.GetBytes(body, "model").String())
}

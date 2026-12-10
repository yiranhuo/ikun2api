package service

// 签名引擎的运行时装配：设置读取、引擎缓存、开关判定。
//
// 设计取舍
// ========
// 引擎构造要解 hex 密钥，成本不高但没必要每次请求都做，所以按「密钥串」缓存
// 实例——面板里换密钥立刻生效，不换就一直复用。
//
// 设置存独立 key（thinking_signature_engine_settings），不塞进 rectifier_settings：
// 整流器那套是「被上游 400 之后怎么修复」，这套是「主动换签」，语义完全不同，
// 混在一个 JSON 里会让运维看不明白自己在开什么。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
)

// SettingKeyThinkingSignatureEngine 签名引擎设置键。
const SettingKeyThinkingSignatureEngine = "thinking_signature_engine_settings"

// ThinkingSignatureEngineSettings 是面板上那一组开关。
//
// Mode 只有两种取值：
//   - passthrough：完全不碰签名，上游给什么就下发什么（默认，行为等同未打补丁）
//   - rewrite：把上游真签名换成我们自己的签名，下发给客户端；客户端带回来时
//     先用映射表换回真签名再上送
type ThinkingSignatureEngineSettings struct {
	Enabled bool                  `json:"enabled"`
	Mode    ThinkingSignatureMode `json:"mode"`
	Secret  string                `json:"secret"`
	// RejectUnknown 客户端带上来的签名既不是我们签的、映射表里也没有时，
	// 直接 400。关掉它会退化成一个真正不校验的壳，只在本机调试时关。
	RejectUnknown bool `json:"reject_unknown"`
	// KeepUpstreamMapping 记住「假签名 → 上游真签名」，第二轮才能换回去。
	// 关掉等于第二轮起必然 400，仅在不需要多轮对话的场景下可关。
	KeepUpstreamMapping bool `json:"keep_upstream_mapping"`
	// MappingTTLSeconds 映射表过期时间（秒），<=0 用默认 7 天。
	MappingTTLSeconds int `json:"mapping_ttl_seconds"`
	// AllGroups 是否对全部分组生效。
	//
	// 与 GroupIDs 是「二选一」的关系，必须显式声明，不再用空数组表示全部：
	//   - AllGroups=true  → 全部分组换签（GroupIDs 被忽略）
	//   - AllGroups=false → 只有落在 GroupIDs 里的分组换签
	//   - 两者都是空/零值 → 谁都不换签（安全的一侧兜底）
	//
	// 为什么要这个字段：老语义是「GroupIDs 为空 = 全部生效」，面板上把分组
	// 清掉再保存，全站立刻变成都换签——而「清空选择」在人的直觉里是「不要
	// 限制」的反面（不生效）。默认值必须落在「不生效」这一侧，否则一次误保存
	// 就把别人的分组也换掉了。
	AllGroups bool `json:"all_groups,omitempty"`
	// GroupIDs 换签生效的分组白名单，仅在 AllGroups=false 时有效。
	//
	// 非空时只有请求实际落在这些分组里的流量才换签，其余分组原样透传——
	// 同一个上游账号被多个分组的 key 共用时，靠这个把「要不要换签」拆开。
	//
	// 粒度是**请求级**：判定读 ctx 里认证中间件放进去的分组，而不是账号
	// 属性。所以同一账号在两个分组下会被分别处理，不需要按账号打标。
	GroupIDs []int64 `json:"group_ids,omitempty"`
	// BindThinkingContent 换签时把思考正文摘要绑进映射，回放时校验正文未被替换。
	//
	// 开启后：客户端把我们签的签名配上另一段思考正文送回来 → 本地 400。
	// 关闭后：只按签名换回真签名，不校验正文（等同未打补丁时的行为）。
	//
	// 官方对「换正文」是不报错的（实测回 200），这条属于网关自加的防伪；
	// 如果某条线路的客户端会自行改写历史思考正文（例如本地裁剪/重排），
	// 开着会误伤，可在面板关掉。
	BindThinkingContent bool `json:"bind_thinking_content"`
}

// DefaultThinkingSignatureEngineSettings 默认全关，保证打完补丁不改变任何既有行为。
func DefaultThinkingSignatureEngineSettings() ThinkingSignatureEngineSettings {
	return ThinkingSignatureEngineSettings{
		Enabled:             false,
		Mode:                ThinkingSignatureModePassthrough,
		Secret:              "",
		RejectUnknown:       true,
		KeepUpstreamMapping: true,
		MappingTTLSeconds:   int(thinkingSignatureDefaultMappingTTL.Seconds()),
		// 正文绑定默认开：官方不查这条，属于网关自加的防伪。
		// 只在客户端会自行改写历史思考正文时才需要关。
		BindThinkingContent: true,
	}
}

// normalizeThinkingSignatureGroupIDs 去重、剔除非正 id、并稳定排序。
//
// 面板上重复勾选或传 0 都不该让「白名单」变成意外放行，这里一次性收干净；
// 排序只是为了让写入的 JSON 稳定，避免同一份配置反复产生不同字节。
func normalizeThinkingSignatureGroupIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// thinkingSignatureGroupAllowed 判断当前请求是否落在换签生效范围内。
//
// 语义（与老版本相反，这是一次刻意的收紧）：
//   - allGroups=true        → 全部放行，GroupIDs 不参与判定
//   - allGroups=false + 非空白名单 → 只放行命中的分组
//   - allGroups=false + 空白名单   → **谁都不放行**
//
// 老版本把「白名单为空」当全部放行，结果是面板上清空分组保存 = 全站换签。
// 换签是「改动上游签名」的动作，默认必须落在不生效这一侧：要么显式打开
// 全部分组，要么显式列出分组，否则一律不换。
//
// 分组来自认证中间件写进 ctx 的 *Group；拿不到分组时按「不在白名单」处理。
func thinkingSignatureGroupAllowed(ctx context.Context, allGroups bool, groupIDs []int64) bool {
	if allGroups {
		return true
	}
	if len(groupIDs) == 0 {
		return false
	}
	group, ok := ctx.Value(ctxkey.Group).(*Group)
	if !ok || group == nil || group.ID <= 0 {
		return false
	}
	for _, id := range groupIDs {
		if id == group.ID {
			return true
		}
	}
	return false
}

// GetThinkingSignatureEngineSettings 读取设置；键不存在或解析失败一律回落默认值。
func (s *SettingService) GetThinkingSignatureEngineSettings(ctx context.Context) ThinkingSignatureEngineSettings {
	settings := DefaultThinkingSignatureEngineSettings()
	if s == nil {
		return settings
	}
	value, err := s.settingRepo.GetValue(ctx, SettingKeyThinkingSignatureEngine)
	if err != nil || strings.TrimSpace(value) == "" {
		return settings
	}
	var stored ThinkingSignatureEngineSettings
	if err := json.Unmarshal([]byte(value), &stored); err != nil {
		logger.LegacyPrintf("service.setting", "[thinking signature] invalid settings json, fallback to default: %v", err)
		return settings
	}
	settings.Enabled = stored.Enabled
	settings.Mode = stored.Mode
	settings.Secret = stored.Secret
	settings.RejectUnknown = stored.RejectUnknown
	settings.KeepUpstreamMapping = stored.KeepUpstreamMapping
	settings.BindThinkingContent = stored.BindThinkingContent
	if stored.MappingTTLSeconds > 0 {
		settings.MappingTTLSeconds = stored.MappingTTLSeconds
	}
	settings.AllGroups = stored.AllGroups
	settings.GroupIDs = normalizeThinkingSignatureGroupIDs(stored.GroupIDs)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &fields); err == nil {
		// 老版本落库的 JSON 没有 bind_thinking_content 字段，缺字段回填 true，
		// 否则 Go 零值 false 会把默认开启的防伪静默关掉。
		if _, ok := fields["bind_thinking_content"]; !ok {
			settings.BindThinkingContent = DefaultThinkingSignatureEngineSettings().BindThinkingContent
		}
		// 老版本也没有 all_groups 字段，那时「名单为空」的语义就是全部分组生效。
		// 缺字段 + 名单为空时补成 AllGroups=true，让老配置在新代码下行为不变；
		// 缺字段但名单非空则落 false，语义本来就是「只那几个分组」，一致。
		if _, ok := fields["all_groups"]; !ok && len(settings.GroupIDs) == 0 {
			settings.AllGroups = true
		}
	}
	if settings.Mode != ThinkingSignatureModeRewrite {
		settings.Mode = ThinkingSignatureModePassthrough
	}
	return settings
}

// SetThinkingSignatureEngineSettings 写入设置。密钥为空时由引擎侧现生成一把。
func (s *SettingService) SetThinkingSignatureEngineSettings(ctx context.Context, settings ThinkingSignatureEngineSettings) error {
	if s == nil {
		return errors.New("setting service is nil")
	}
	if settings.Mode != ThinkingSignatureModeRewrite {
		settings.Mode = ThinkingSignatureModePassthrough
	}
	settings.GroupIDs = normalizeThinkingSignatureGroupIDs(settings.GroupIDs)
	if settings.AllGroups {
		// 全开时把名单清掉：存一份「全开 + 还留着旧名单」的配置，日后有人把
		// AllGroups 关掉会突然只对那几个分组生效，是个很难查的坑。
		settings.GroupIDs = nil
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return fmt.Errorf("marshal thinking signature settings: %w", err)
	}
	return s.settingRepo.Set(ctx, SettingKeyThinkingSignatureEngine, string(data))
}

// thinkingSignatureRuntime 按密钥缓存引擎实例。
type thinkingSignatureRuntime struct {
	mu       sync.Mutex
	secret   string
	engine   *ThinkingSignatureEngine
	fallback *ThinkingSignatureEngine
}

// engineFor 返回密钥对应的引擎；密钥变了就重建，没变就复用。
func (r *thinkingSignatureRuntime) engineFor(secret string) *ThinkingSignatureEngine {
	secret = strings.TrimSpace(secret)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.engine != nil && r.secret == secret {
		return r.engine
	}
	engine := NewThinkingSignatureEngine(secret)
	r.engine = engine
	r.secret = secret
	return engine
}

// effectiveSecret 返回密钥；面板没填时用进程级随机密钥。
// 用固定兜底而不是每次随机：进程重启前映射表还能对上，
// 否则每重启一次所有历史签名全废。
func (r *thinkingSignatureRuntime) effectiveSecret(configured string) string {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		return configured
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fallback == nil {
		r.fallback = NewThinkingSignatureEngine("")
	}
	return r.fallback.SecretHex()
}

// thinkingSignatureRewriteActive 判断当前是否处于换签模式。
// 供入方向在转发前决定要不要做真签名还原。
func (s *GatewayService) thinkingSignatureRewriteActive(ctx context.Context) bool {
	if s == nil || s.settingService == nil {
		return false
	}
	settings := s.settingService.GetThinkingSignatureEngineSettings(ctx)
	if !settings.Enabled || settings.Mode != ThinkingSignatureModeRewrite {
		return false
	}
	// 分组白名单：空表示全部生效；非空时只放行白名单里的分组。
	// 判定放在 Enabled/Mode 之后，关掉引擎时连 ctx 都不用看。
	return thinkingSignatureGroupAllowed(ctx, settings.AllGroups, settings.GroupIDs)
}

// thinkingSignatureRejectUnknown 假签名查不到对应真签名时是否拒绝。
func (s *GatewayService) thinkingSignatureRejectUnknown(ctx context.Context) bool {
	if s == nil || s.settingService == nil {
		return true
	}
	return s.settingService.GetThinkingSignatureEngineSettings(ctx).RejectUnknown
}

// newThinkingSignatureUnknownError 构造一条与官方**逐字一致**的签名错误。
//
// 早期版本会在文案后面追加 ": signature was not issued by this gateway: no
// upstream signature recorded"，那是本引擎独有的指纹——判据分析师只要比对
// 一次就能认出是网关自己产的。现在统一用官方原文，不做任何追加。
func newThinkingSignatureUnknownError(position string) error {
	return errors.New(SignatureErrorTextFromPosition(position, nil))
}

// newThinkingSignatureFieldMissingError 对应官方「thinking 块压根没有 signature 字段」
// 的 400。官方原文实测：
//
//	messages.1.content.0.thinking.signature: Field required
//
// 注意这与「签名为空字符串」是两回事——空串官方放行 200。
func newThinkingSignatureFieldMissingError(position string) error {
	// 官方实测原文：messages.1.content.0.thinking.signature: Field required
	return fmt.Errorf("%s.thinking.signature: Field required", position)
}

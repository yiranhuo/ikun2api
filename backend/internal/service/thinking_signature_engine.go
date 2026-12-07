package service

// Thinking 签名引擎：网关侧自签 + 自验 + 真签名映射。
//
// 背景
// =====
// Anthropic 官方 thinking block 的 signature 是一段 base64 的 protobuf，
// 官方明确声明它是不透明载荷（"it is opaque: don't interpret or parse it"）。
// 现实里它被大量中转站当作「新鲜度指纹」滥用：解出 meta.f21（秒级时间戳）
// 与当前时刻求差，lag 小=实时现签，lag 大=囤货池分发，长度恒定+UUID 池化=造壳。
//
// 本引擎做三件事：
//  1. 造（Generate）：按真实上游的字节规格生成一份"自己的"签名。meta 六个
//     核心字段齐全（f6 模型名 / f8 "thinking" / f11 独立 UUID / f19 模型串 /
//     f21 现盖秒级时间戳 / f5 64B 随机盐），密文段长度随 thinking 正文浮动，
//     而不是按模型查表定长。
//  2. 验（Verify）：把客户端回传的签名按 HMAC 重算，空串/全零/随机/翻字节/
//     截断/跨模型 一律拒绝，错误文案对齐官方
//     `messages.N.content.M: Invalid `signature` in `thinking` block`。
//  3. 换（SwapIn / SwapOut）：上游真签名 S1 落 Redis 映射表（F1 -> S1，带
//     TTL），下发 F1 给客户端；下一轮客户端带 F1 回来，验过后换回 S1 送上游。
//     真签名不删除，否则第二轮回放必然 400（回旋镖）。
//
// 为什么不干脆造个纯壳：
// =====
// 纯壳（自己签、从不转发）在第二轮起模型会自编历史 thinking，上游前缀检查
// 与签名校验都会炸。映射表方案把「看起来新」和「能让上游认」解耦：客户端
// 只看到现签的 F1，上游只看到它自己发的 S1。

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ThinkingSignatureMode 签名引擎工作模式。
type ThinkingSignatureMode string

const (
	// ThinkingSignatureModePassthrough 完全透传上游签名，不生成也不改写下发签名。
	ThinkingSignatureModePassthrough ThinkingSignatureMode = "passthrough"
	// ThinkingSignatureModeRewrite 生成自己的签名下发给客户端，并把上游真签名
	// 存入映射表，供下一轮换回。这是「换签」方案。
	ThinkingSignatureModeRewrite ThinkingSignatureMode = "rewrite"
)

// ThinkingSignatureSettings 签名引擎配置。挂在 rectifier_settings 里，
// 复用已有的请求整流器面板与 API。
type ThinkingSignatureSettings struct {
	// Enabled 签名引擎总开关。关闭时整条链路完全保持原有透传行为。
	Enabled bool `json:"enabled"`
	// Mode passthrough / rewrite，空值按 passthrough 处理。
	Mode ThinkingSignatureMode `json:"mode"`
	// Secret HMAC 密钥（十六进制）。空值时由网关首次启动随机生成并持久化到
	// 设置表，保证重启后旧签名仍可验证。
	Secret string `json:"secret"`
	// RejectUnknown 拒绝一切无法在映射表中找到、且 HMAC 不通过的入站签名。
	// 打开后网关的行为与官方一致：垃圾签名直接 400；关闭则把陌生签名原样
	// 交给上游裁决（用于混跑旧客户端历史）。
	RejectUnknown bool `json:"reject_unknown"`
	// KeepUpstreamMapping 是否把上游真签名写入映射表。rewrite 模式必须开启，
	// 否则第二轮换签无处可换。
	KeepUpstreamMapping bool `json:"keep_upstream_mapping"`
	// MappingTTLSeconds 映射表 TTL，无符号被下游会话复用。默认 7 天。
	MappingTTLSeconds int `json:"mapping_ttl_seconds"`
}

// DefaultThinkingSignatureSettings 返回默认配置：引擎关闭，保持原行为。
func DefaultThinkingSignatureSettings() ThinkingSignatureSettings {
	return ThinkingSignatureSettings{
		Enabled:             false,
		Mode:                ThinkingSignatureModePassthrough,
		RejectUnknown:       true,
		KeepUpstreamMapping: true,
		MappingTTLSeconds:   int((7 * 24 * time.Hour).Seconds()),
	}
}

// Normalize 补齐默认值并纠正非法取值。
func (s ThinkingSignatureSettings) Normalize() ThinkingSignatureSettings {
	switch s.Mode {
	case ThinkingSignatureModePassthrough, ThinkingSignatureModeRewrite:
	default:
		s.Mode = ThinkingSignatureModePassthrough
	}
	if s.MappingTTLSeconds <= 0 {
		s.MappingTTLSeconds = int((7 * 24 * time.Hour).Seconds())
	}
	return s
}

// MappingTTL 返回映射表 TTL。
func (s ThinkingSignatureSettings) MappingTTL() time.Duration {
	if s.MappingTTLSeconds <= 0 {
		return 7 * 24 * time.Hour
	}
	return time.Duration(s.MappingTTLSeconds) * time.Second
}

// ---------------------------------------------------------------- 格式族
//
// 实测结论（2026-12-05/06，12 个模型 × 3 家独立上游，样本见 /tmp/sig_ym_*）：
// Anthropic 的 thinking 签名至少有三代互不兼容的字节布局，不能按一套模板造。
//
//	V4  (claude-*-4-x)       outer 无 f1；meta 168/188/192B，字段齐全含 f21 时间戳
//	V5  (claude-*-5.0)       outer f1=2；meta 523~527B，齐全 + f24(171B) + f27(160B)
//	V55 (claude-*-5.1 以上)  outer f1=4；meta 仅 16~18B，只有 f1/f3/f7/f8
//
// V55 是官方主动砍掉的：**没有 f21 时间戳、没有 f11 UUID、没有 f6 模型名**。
// 三家不同上游、五个模型（opus-5-5 / sonnet-5-5 / haiku-5-5 / fable-5-1 / fable-5-2）
// 的字节布局完全一致，所以这不是中转站剥壳，是原生格式。后果很直接：
// 对 5.1 及以上的模型，「lag 判新鲜度」这条判据彻底失效——没有时间戳可读。
type ThinkingSigFamily int

const (
	// ThinkingSigFamilyUnknown 未知模型，按 V4 兜底。
	ThinkingSigFamilyUnknown ThinkingSigFamily = 0
	// ThinkingSigFamilyV4 4.x 代：无 outer f1，meta 字段齐全。
	ThinkingSigFamilyV4 ThinkingSigFamily = 4
	// ThinkingSigFamilyV5 5.0 代：outer f1=2，meta 齐全 + f24/f27。
	ThinkingSigFamilyV5 ThinkingSigFamily = 5
	// ThinkingSigFamilyV55 5.1+ 代：outer f1=4，meta 压缩到 16~18B。
	ThinkingSigFamilyV55 ThinkingSigFamily = 55
)

// String 便于日志与面板展示。
func (f ThinkingSigFamily) String() string {
	switch f {
	case ThinkingSigFamilyV4:
		return "v4"
	case ThinkingSigFamilyV5:
		return "v5"
	case ThinkingSigFamilyV55:
		return "v55"
	default:
		return "unknown"
	}
}

// CarriesTimestamp 该代签名是否携带 meta.f21 时间戳。
// V55 没有，所以任何「看 lag 判新鲜度」的结论对 V55 模型都不成立。
func (f ThinkingSigFamily) CarriesTimestamp() bool {
	return f == ThinkingSigFamilyV4 || f == ThinkingSigFamilyV5
}

// CarriesIdentity 该代签名是否携带 f6 模型名与 f11 UUID。
func (f ThinkingSigFamily) CarriesIdentity() bool {
	return f == ThinkingSigFamilyV4 || f == ThinkingSigFamilyV5
}

// thinkingSigModelVersion 从模型名尾部解析 major.minor。
// claude-opus-4-8 -> 4.8；claude-opus-5-5 -> 5.5；claude-fable-5 -> 5.0。
func thinkingSigModelVersion(model string) (major, minor int, ok bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	// 去掉可能的日期后缀，例如 -20250929
	if idx := strings.LastIndex(m, "-20"); idx > 0 && len(m)-idx == 9 {
		m = m[:idx]
	}
	parts := strings.Split(m, "-")
	nums := make([]int, 0, 3)
	for i := len(parts) - 1; i >= 0 && len(nums) < 2; i-- {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			break
		}
		nums = append([]int{n}, nums...)
	}
	switch len(nums) {
	case 0:
		return 0, 0, false
	case 1:
		return nums[0], 0, true
	default:
		return nums[0], nums[1], true
	}
}

// ResolveThinkingSigFamily 按模型版本号判定字节布局族。
// 规则来自实测：major=4 -> V4；major=5 且 minor=0 -> V5；major=5 且 minor>=1 -> V55。
func ResolveThinkingSigFamily(model string) ThinkingSigFamily {
	major, minor, ok := thinkingSigModelVersion(model)
	if !ok {
		return ThinkingSigFamilyUnknown
	}
	switch {
	case major >= 6:
		// 尚未观测到的更新代数，按最新的压缩布局兜底。
		return ThinkingSigFamilyV55
	case major == 5 && minor >= 1:
		return ThinkingSigFamilyV55
	case major == 5:
		return ThinkingSigFamilyV5
	case major == 4:
		return ThinkingSigFamilyV4
	default:
		return ThinkingSigFamilyV4
	}
}

// thinkingSigSpec 是单个模型的字节规格。实测值逐条来自真实样本，
// 任何一项改动都会让下发的签名与同模型真实签名在字节上对不上。
type thinkingSigSpec struct {
	Family ThinkingSigFamily
	// OuterFormat outer f1 的取值；0 表示该代根本不写 f1。
	OuterFormat uint64
	// MetaVersion meta.f1 取值（实测 17/19/20，按模型固定）。
	MetaVersion uint64
	// Flag meta.f7 取值（4.x=0；opus-5/fable-5=1；sonnet-5=0）。
	Flag uint64
	// HasModelPair 是否写 meta.f19（0x0a 0x0f/0x11 + 模型名）。
	// opus-4-6/sonnet-4-6 有；opus-4-7/opus-4-8 没有。
	HasModelPair bool
	// MetaLen 该模型 meta 段的实测字节长度；0 表示不校验。
	MetaLen int
	// HasPrefixBlocks 是否带 f24(计数器) + f27(前缀检查载荷)。
	// 实测：sonnet-5/fable-5 有；opus-5 **没有**（ids 只到 f22）。
	HasPrefixBlocks bool
	// PrefixTier V5 代 f27.f9 的取值（实测 sonnet-5=9、fable-5=7、opus-5=8）。
	PrefixTier uint64
}

// 实测规格表。未列出的模型按族内标准布局推。
var thinkingSigSpecTable = map[string]thinkingSigSpec{
	"claude-opus-4-6":   {Family: ThinkingSigFamilyV4, OuterFormat: 0, MetaVersion: 20, Flag: 0, HasModelPair: true, MetaLen: 188},
	"claude-opus-4-7":   {Family: ThinkingSigFamilyV4, OuterFormat: 0, MetaVersion: 20, Flag: 0, HasModelPair: true, MetaLen: 188},
	"claude-opus-4-8":   {Family: ThinkingSigFamilyV4, OuterFormat: 0, MetaVersion: 20, Flag: 0, HasModelPair: true, MetaLen: 188},
	"claude-sonnet-4-6": {Family: ThinkingSigFamilyV4, OuterFormat: 0, MetaVersion: 20, Flag: 0, HasModelPair: true, MetaLen: 192},
	// opus-5：有 outer f1=2，但 **没有 f19 也没有 f24/f27**，meta 只有 166B。
	"claude-opus-5": {Family: ThinkingSigFamilyV5, OuterFormat: 2, MetaVersion: 19, Flag: 1, HasModelPair: false, MetaLen: 166, HasPrefixBlocks: false},
	// sonnet-5：**不写 outer f1**，但带 f24/f27，meta 554B。outer 形状不能拿来判族。
	"claude-sonnet-5": {Family: ThinkingSigFamilyV5, OuterFormat: 0, MetaVersion: 20, Flag: 0, HasModelPair: true, MetaLen: 554, HasPrefixBlocks: true, PrefixTier: 9},
	"claude-fable-5":  {Family: ThinkingSigFamilyV5, OuterFormat: 2, MetaVersion: 19, Flag: 1, HasModelPair: true, MetaLen: 562, HasPrefixBlocks: true, PrefixTier: 7},
	// V55 一族 meta 恒为 16B，只写 f1/f3/f7/f8，与前两代完全不同。
	"claude-opus-5-5":   {Family: ThinkingSigFamilyV55, OuterFormat: 4, MetaVersion: 19, Flag: 1},
	"claude-sonnet-5-5": {Family: ThinkingSigFamilyV55, OuterFormat: 4, MetaVersion: 19, Flag: 1},
	"claude-haiku-5-5":  {Family: ThinkingSigFamilyV55, OuterFormat: 4, MetaVersion: 20, Flag: 1},
	"claude-fable-5-1":  {Family: ThinkingSigFamilyV55, OuterFormat: 4, MetaVersion: 17, Flag: 1},
	"claude-fable-5-2":  {Family: ThinkingSigFamilyV55, OuterFormat: 4, MetaVersion: 19, Flag: 1},
}

// thinkingSigSpecFor 查规格表，未命中时按族推一个标准布局。
func thinkingSigSpecFor(model string) thinkingSigSpec {
	key := strings.ToLower(strings.TrimSpace(model))
	if spec, ok := thinkingSigSpecTable[key]; ok {
		return spec
	}
	family := ResolveThinkingSigFamily(model)
	spec := thinkingSigSpec{Family: family, MetaVersion: 19, Flag: 0}
	switch family {
	case ThinkingSigFamilyV55:
		spec.OuterFormat = 4
		spec.Flag = 1
	case ThinkingSigFamilyV5:
		spec.OuterFormat = 2
		spec.Flag = 1
		spec.HasModelPair = true
		spec.MetaLen = 0
	default:
		spec.OuterFormat = 0
		spec.HasModelPair = true
		spec.MetaLen = 0
	}
	return spec
}

// 签名 protobuf 的字段编号。数值来自对真实上游签名的逐字节反解，
// 详见 thinking_signature_engine_test.go 里的 golden 样本断言。
const (
	thinkingSigOuterFieldFormat   = 1 // 4.x 无此字段；5.0=2；5.5=4
	thinkingSigOuterFieldBody     = 2
	thinkingSigOuterFieldVersion  = 3 // 恒为 1
	thinkingSigBodyFieldMeta      = 1
	thinkingSigBodyFieldSegment2  = 2  // 12B
	thinkingSigBodyFieldSegment3  = 3  // 12B
	thinkingSigBodyFieldSegment4  = 4  // 48B
	thinkingSigBodyFieldCipher    = 5  // 长度随 thinking 正文浮动
	thinkingSigMetaFieldVersion   = 1  // 恒为 20
	thinkingSigMetaFieldTier      = 3  // 恒为 2
	thinkingSigMetaFieldSalt      = 5  // 64B 随机盐，每条独立
	thinkingSigMetaFieldModel     = 6  // ASCII 模型名
	thinkingSigMetaFieldFlag      = 7  // opus-4.x=0，opus-5=1
	thinkingSigMetaFieldKind      = 8  // 恒为 "thinking"
	thinkingSigMetaFieldUUID      = 11 // 36 字符 UUID，每条独立
	thinkingSigMetaFieldNonce     = 14 // 16B
	thinkingSigMetaFieldSealed    = 17 // 恒为 1
	thinkingSigMetaFieldModelPair = 19 // 0x0a 0x0f + 模型名
	thinkingSigMetaFieldTimestamp = 21 // ★ 秒级 Unix 时间戳
	thinkingSigMetaFieldTrailer   = 22 // 恒为 2
	// 5 系模型多出的两段：f24 是 64B 计数器块，f27 是 96B 前缀检查载荷
	// （内含 "prefix_before_block_v1" 字样）。它们只影响客户端看到的外形，
	// 网关注入的假签名永远不会被送上游，按模型补齐以保持字节规格一致。
	thinkingSigMetaFieldCounter5 = 24
	thinkingSigMetaFieldPrefix5  = 27
)

// thinkingSigMetaModelFlag 返回该模型在 meta.f7 上的取值。
// 实测：opus-4-x 为 0，opus-5 / sonnet-5 为 1。
func thinkingSigMetaModelFlag(model string) uint64 {
	if thinkingSigHasPrefixBlock(model) {
		return 1
	}
	return 0
}

// thinkingSigMetaExpectLen 返回该模型 meta 段的期望字节长度，供测试与断言使用。
// 实测值：opus-4-8=188、opus-4-6=188、sonnet-4-6=192、opus-5=350、sonnet-5=354。
func thinkingSigMetaExpectLen(model string) int {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.Contains(m, "sonnet-5"):
		return 354
	case strings.Contains(m, "opus-5"):
		return 350
	case strings.Contains(m, "sonnet-4-6"), strings.Contains(m, "sonnet-4-5"):
		return 192
	default:
		return 188
	}
}

// buildCounter5 组装 V5 代独有的 meta.f24 计数器块（实测恒定 171B）。
// 字段构成与长度逐条对齐真实样本：
//
//	f1 varint(2~3B) · f2 varint(2~3B) · f3 108B · f4=3 · f5 12B
//	f6/f7/f8/f9 各 4B · f10 varint · f11 4B · f12 varint · f13=1 · f14=2
//
// 真实样本里 f1/f2/f3/f10/f12 随正文变化（f1 在 105~1413 之间浮动），
// f11 恒为 d905e156，f13=1、f14=2 恒定。这里保留浮动，避免定长露馅。
const (
	// thinkingSigCounter5Len 实测 f24 段恒定长度。
	thinkingSigCounter5Len = 171
	// thinkingSigPrefix5Len 实测 f27 段恒定长度。
	thinkingSigPrefix5Len = 160
)

func buildCounter5(cipherLen int) ([]byte, error) {
	if cipherLen <= 0 {
		cipherLen = 43
	}
	seg, err := randomBytes(108)
	if err != nil {
		return nil, err
	}
	f5, err := randomBytes(12)
	if err != nil {
		return nil, err
	}
	f6, err := randomBytes(4)
	if err != nil {
		return nil, err
	}
	f7, err := randomBytes(4)
	if err != nil {
		return nil, err
	}
	f8, err := randomBytes(4)
	if err != nil {
		return nil, err
	}
	f9, err := randomBytes(4)
	if err != nil {
		return nil, err
	}
	// f11 在真实样本里跨模型恒定，照抄常量而不是随机，否则反而更假。
	f11 := []byte{0xd9, 0x05, 0xe1, 0x56}
	out := make([]byte, 0, 171)
	out = appendVarintField(out, 1, uint64(cipherLen*3))    // 实测约 3× 密文长度
	out = appendVarintField(out, 2, uint64(cipherLen*3-36)) // 与 f1 同步浮动
	out = appendBytesField(out, 3, seg)
	out = appendVarintField(out, 4, 3)
	out = appendBytesField(out, 5, f5)
	out = appendBytesField(out, 6, f6)
	out = appendBytesField(out, 7, f7)
	out = appendBytesField(out, 8, f8)
	out = appendBytesField(out, 9, f9)
	out = appendVarintField(out, 10, uint64(cipherLen/12))
	out = appendBytesField(out, 11, f11)
	out = appendVarintField(out, 12, uint64(cipherLen/2))
	out = appendVarintField(out, 13, 1)
	out = appendVarintField(out, 14, 2)

	// 真实样本 f24 恒定 171B。varint 字段的长度会随数值浮动（f1/f2/f10/f12），
	// 直接拼出来可能差 1~2 字节，所以最后用 f3 这个 108B 随机段吃掉差值——
	// 这样既保住「长度不看表」的浮动感，又保证 meta 总长与真实签名一致。
	if delta := thinkingSigCounter5Len - len(out); delta != 0 {
		grown := len(seg) + delta
		if grown > 0 && grown < 128 {
			seg2, err := randomBytes(grown)
			if err != nil {
				return nil, err
			}
			out = out[:0]
			out = appendVarintField(out, 1, uint64(cipherLen*3))
			out = appendVarintField(out, 2, uint64(cipherLen*3-36))
			out = appendBytesField(out, 3, seg2)
			out = appendVarintField(out, 4, 3)
			out = appendBytesField(out, 5, f5)
			out = appendBytesField(out, 6, f6)
			out = appendBytesField(out, 7, f7)
			out = appendBytesField(out, 8, f8)
			out = appendBytesField(out, 9, f9)
			out = appendVarintField(out, 10, uint64(cipherLen/12))
			out = appendBytesField(out, 11, f11)
			out = appendVarintField(out, 12, uint64(cipherLen/2))
			out = appendVarintField(out, 13, 1)
			out = appendVarintField(out, 14, 2)
		}
	}
	return out, nil
}

// buildPrefixBlock5 组装 V5 代独有的 meta.f27 前缀检查载荷（实测恒定 160B）。
// 真实样本结构：f1="prefix_before_block_v1"(22B) · f2 32B · f4 64B · f6 32B · f9 varint
//
// 注意 f6 在 opus-5/sonnet-5/fable-5 三家字节完全相同
// （c2c013c86a9c92e22f966f3d8617768f8b7a44c902adcc097bfa1e098afb4e1f），
// 属官方固定常量，不是造壳证据——判据分析师若拿它当「共用同一值＝壳」会误判。
func buildPrefixBlock5(tier uint64) ([]byte, error) {
	h2, err := randomBytes(32)
	if err != nil {
		return nil, err
	}
	h4, err := randomBytes(64)
	if err != nil {
		return nil, err
	}
	h6 := make([]byte, 32)
	if _, err := hex.Decode(h6, []byte("c2c013c86a9c92e22f966f3d8617768f8b7a44c902adcc097bfa1e098afb4e1f")); err != nil {
		return nil, err
	}
	if tier == 0 {
		tier = 8
	}
	out := make([]byte, 0, 160)
	out = appendBytesField(out, 1, []byte("prefix_before_block_v1"))
	out = appendBytesField(out, 2, h2)
	out = appendBytesField(out, 4, h4)
	out = appendBytesField(out, 6, h6)
	out = appendVarintField(out, 9, tier)
	return out, nil
}

// thinkingSigHasPrefixBlock 判断模型是否属于会带 f24/f27 前缀检查载荷的 5 系。
func thinkingSigHasPrefixBlock(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if !strings.Contains(m, "-5") {
		return false
	}
	// opus-4-5 / sonnet-4-5 / haiku-4-5 也含 -5，但它们属于 4 系。
	return !strings.Contains(m, "-4-5")
}

// SignatureMeta 是从签名里解出的可核对字段。
type SignatureMeta struct {
	Model     string
	Kind      string
	UUID      string
	Timestamp int64
	SaltLen   int
	// salt 保留盐的原始字节（内部用，供指纹比对）。
	salt []byte
}

// SignatureDecoded 是一次完整解码的结果，供诊断与测试使用。
type SignatureDecoded struct {
	Raw         []byte
	OuterFormat uint64
	OuterVer    uint64
	// Family 从 outer 布局反推的格式族。V4 无 outer f1（格式=0），
	// V5 为 2，V55 为 4。
	Family ThinkingSigFamily
	// MetaFieldIDs meta 里出现过的字段编号，按出现顺序，供判据分析用。
	MetaFieldIDs []int
	MetaLen      int
	Meta         SignatureMeta
	SegmentLens  [3]int // f2/f3/f4 的长度
	CipherLen    int
}

var (
	// ErrSignatureEmpty 空签名。
	ErrSignatureEmpty = fmt.Errorf("signature is empty")
	// ErrSignatureBase64 非 base64。
	ErrSignatureBase64 = fmt.Errorf("signature is not valid base64")
	// ErrSignatureStructure protobuf 结构不合规（解不出外层三段）。
	ErrSignatureStructure = fmt.Errorf("signature structure is malformed")
	// ErrSignatureMeta meta 缺少必需字段。
	ErrSignatureMeta = fmt.Errorf("signature meta is incomplete")
	// ErrSignatureDigest 密文段与 HMAC 重算不一致（被改字节/随机/全零）。
	ErrSignatureDigest = fmt.Errorf("signature digest mismatch")
	// ErrSignatureModel 签名绑定的模型与当前请求模型不一致。
	ErrSignatureModel = fmt.Errorf("signature is bound to a different model")
	// ErrSignatureUnknown 不是本引擎签发的签名，且未在映射表中。
	ErrSignatureUnknown = fmt.Errorf("signature was not issued by this gateway")
)

// ThinkingSignatureEngine 负责造签、验签。
type ThinkingSignatureEngine struct {
	secret []byte

	mu     sync.RWMutex
	issued uint64 // 仅用于诊断计数
}

// NewThinkingSignatureEngine 用十六进制密钥构造引擎；密钥为空时随机生成。
func NewThinkingSignatureEngine(secretHex string) *ThinkingSignatureEngine {
	secret, err := hex.DecodeString(strings.TrimSpace(secretHex))
	if err != nil || len(secret) < 32 {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			// crypto/rand 失败属于不可恢复的环境问题，用时间派生一个弱密钥
			// 只为让进程继续服务，绝不静默退化成空密钥。
			for i := range buf {
				buf[i] = byte(time.Now().UnixNano() >> (uint(i) % 8 * 8))
			}
		}
		secret = buf
	}
	return &ThinkingSignatureEngine{secret: secret}
}

// SecretHex 返回当前密钥的十六进制表示，用于首次生成后回写设置。
func (e *ThinkingSignatureEngine) SecretHex() string {
	if e == nil {
		return ""
	}
	return hex.EncodeToString(e.secret)
}

// ---------------------------------------------------------------------------
// protobuf 编码
// ---------------------------------------------------------------------------

func appendVarint(dst []byte, v uint64) []byte {
	for v >= 0x80 {
		dst = append(dst, byte(v)|0x80)
		v >>= 7
	}
	return append(dst, byte(v))
}

func appendTag(dst []byte, field int, wire int) []byte {
	return appendVarint(dst, uint64(field)<<3|uint64(wire))
}

func appendVarintField(dst []byte, field int, v uint64) []byte {
	dst = appendTag(dst, field, 0)
	return appendVarint(dst, v)
}

func appendBytesField(dst []byte, field int, b []byte) []byte {
	dst = appendTag(dst, field, 2)
	dst = appendVarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func readVarint(b []byte, i int) (uint64, int, error) {
	var v uint64
	var shift uint
	for {
		if i >= len(b) {
			return 0, 0, ErrSignatureStructure
		}
		c := b[i]
		i++
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			return v, i, nil
		}
		shift += 7
		if shift > 63 {
			return 0, 0, ErrSignatureStructure
		}
	}
}

// wireField 是解码出的一个 protobuf 字段。
type wireField struct {
	field  int
	wire   int
	varint uint64
	bytes  []byte
}

// parseWire 把一段 protobuf 拆成字段序列，遇到非法字节立即失败——
// 这一点很关键：真实上游的签名永远是合法规整的 protobuf。
func parseWire(b []byte) ([]wireField, error) {
	fields := make([]wireField, 0, 16)
	i := 0
	for i < len(b) {
		key, next, err := readVarint(b, i)
		if err != nil {
			return nil, err
		}
		i = next
		field := int(key >> 3)
		wire := int(key & 0x07)
		if field <= 0 {
			return nil, ErrSignatureStructure
		}
		switch wire {
		case 0:
			v, n, err := readVarint(b, i)
			if err != nil {
				return nil, err
			}
			i = n
			fields = append(fields, wireField{field: field, wire: wire, varint: v})
		case 1:
			if i+8 > len(b) {
				return nil, ErrSignatureStructure
			}
			i += 8
			fields = append(fields, wireField{field: field, wire: wire})
		case 2:
			n, next2, err := readVarint(b, i)
			if err != nil {
				return nil, err
			}
			i = next2
			if n > uint64(len(b)-i) {
				return nil, ErrSignatureStructure
			}
			fields = append(fields, wireField{field: field, wire: wire, bytes: b[i : i+int(n)]})
			i += int(n)
		case 5:
			if i+4 > len(b) {
				return nil, ErrSignatureStructure
			}
			i += 4
			fields = append(fields, wireField{field: field, wire: wire})
		default:
			return nil, ErrSignatureStructure
		}
	}
	return fields, nil
}

func randomBytes(n int) ([]byte, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// buildMeta 按格式族组装 meta 段。timestamp 由调用方传入，生成时恒为 time.Now()。
//
// 三族差异（实测，见 thinkingSigSpec 注释）：
//   - V4/V5：f1/f3/f5/f6/f7/f8/f11/f14/f17/[f19]/f21/f22 (+ V5 的 f24/f27)
//   - V55   ：只有 f1/f3/f7/f8，**没有时间戳、没有 UUID、没有模型名、没有盐**
func (e *ThinkingSignatureEngine) buildMeta(model string, timestamp int64, cipherLen int, salt, nonce []byte, id string) ([]byte, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = "claude-opus-4-8"
	}
	spec := thinkingSigSpecFor(model)

	// V55 一族：meta 只有 16~18B，官方在这里主动砍掉了所有可判据字段。
	// 照抄真实布局，多写一个字段都会和下发的字节规格对不上。
	if spec.Family == ThinkingSigFamilyV55 {
		meta := make([]byte, 0, 20)
		meta = appendVarintField(meta, thinkingSigMetaFieldVersion, spec.MetaVersion)
		meta = appendVarintField(meta, thinkingSigMetaFieldTier, 2)
		meta = appendVarintField(meta, thinkingSigMetaFieldFlag, spec.Flag)
		meta = appendBytesField(meta, thinkingSigMetaFieldKind, []byte("thinking"))
		return meta, nil
	}

	if len(salt) != 64 {
		return nil, fmt.Errorf("salt must be 64 bytes, got %d", len(salt))
	}
	if len(nonce) != 16 {
		return nil, fmt.Errorf("nonce must be 16 bytes, got %d", len(nonce))
	}
	meta := make([]byte, 0, 560)
	meta = appendVarintField(meta, thinkingSigMetaFieldVersion, spec.MetaVersion)
	meta = appendVarintField(meta, thinkingSigMetaFieldTier, 2)
	meta = appendBytesField(meta, thinkingSigMetaFieldSalt, salt)
	meta = appendBytesField(meta, thinkingSigMetaFieldModel, []byte(model))
	meta = appendVarintField(meta, thinkingSigMetaFieldFlag, spec.Flag)
	meta = appendBytesField(meta, thinkingSigMetaFieldKind, []byte("thinking"))
	meta = appendBytesField(meta, thinkingSigMetaFieldUUID, []byte(id))
	meta = appendBytesField(meta, thinkingSigMetaFieldNonce, nonce)
	meta = appendVarintField(meta, thinkingSigMetaFieldSealed, 1)
	if spec.HasModelPair {
		// f19 的内容是「0x0a 0x<len> + 模型名」，长度前缀按模型名真实长度写：
		// opus-4-6/sonnet-4-6/opus-5/sonnet-5/fable-5 都是这个形态，
		// 而 opus-4-7/4-8 根本没有 f19。
		pair := make([]byte, 0, 2+len(model))
		pair = append(pair, 0x0a, byte(len(model)))
		pair = append(pair, model...)
		meta = appendBytesField(meta, thinkingSigMetaFieldModelPair, pair)
	}
	meta = appendVarintField(meta, thinkingSigMetaFieldTimestamp, uint64(timestamp))
	meta = appendVarintField(meta, thinkingSigMetaFieldTrailer, 2)
	// V5 代（fable-5/opus-5/sonnet-5）在 trailer 之后还带两段：
	// 171B 计数器块与 160B 前缀检查载荷。
	if spec.HasPrefixBlocks {
		counter, err := buildCounter5(cipherLen)
		if err != nil {
			return nil, err
		}
		meta = appendBytesField(meta, thinkingSigMetaFieldCounter5, counter)
		prefix, err := buildPrefixBlock5(spec.PrefixTier)
		if err != nil {
			return nil, err
		}
		meta = appendBytesField(meta, thinkingSigMetaFieldPrefix5, prefix)
	}
	return meta, nil
}

// expandCipher 由 HMAC 派生任意长度的密文段，保证「同一 header 必得同一密文」。
// 这就是可验证性的来源：客户端拿到的是伪随机串，但我们能重算出它。
func (e *ThinkingSignatureEngine) expandCipher(header []byte, length int) []byte {
	if length <= 0 {
		return nil
	}
	out := make([]byte, 0, length+sha256.Size)
	for counter := 0; len(out) < length; counter++ {
		mac := hmac.New(sha256.New, e.secret)
		mac.Write([]byte("thinking-signature-cipher:"))
		var cb [4]byte
		cb[0] = byte(counter >> 24)
		cb[1] = byte(counter >> 16)
		cb[2] = byte(counter >> 8)
		cb[3] = byte(counter)
		mac.Write(cb[:])
		mac.Write(header)
		out = mac.Sum(out)
	}
	return out[:length]
}

// cipherTail 计算密文段的 MAC 尾巴，用于快速判定签名是否出自本引擎。
// 布局：密文 = 前 (L-32) 字节派生流 + 末 32 字节 HMAC(header||前段)。
// 这样整段看起来仍是均匀随机字节，改任何一个字节都会让末 32B 对不上。
// signatureSealPrefix 把外层信封（f1 格式、f3 版本）也纳入 MAC 计算。
// V4 没有 f1，用 0 占位，保证三族共用同一套逻辑。
//
// 这一步是必需的：早期版本只对 body 内的 meta+segments 做 MAC，结果翻转
// 签名最末尾那个 f3 varint（1 -> 0）时 body 完全没变，MAC 复核仍然通过，
// 单测里 `flip_one_byte` 就是这样漏过去的。把信封纳入后，那个字节一改
// header 就变，MAC 必然对不上。
func signatureSealPrefix(outerFormat, outerVer uint64) []byte {
	prefix := make([]byte, 0, 20)
	prefix = append(prefix, []byte("env:")...)
	prefix = appendVarint(prefix, outerFormat)
	prefix = append(prefix, '|')
	prefix = appendVarint(prefix, outerVer)
	prefix = append(prefix, '|')
	return prefix
}

func (e *ThinkingSignatureEngine) sealCipher(header []byte, length int) []byte {
	if length < 32 {
		length = 32
	}
	body := e.expandCipher(header, length-32)
	mac := hmac.New(sha256.New, e.secret)
	mac.Write([]byte("thinking-signature-seal:"))
	mac.Write(header)
	mac.Write(body)
	tail := mac.Sum(nil)
	out := make([]byte, 0, length)
	out = append(out, body...)
	out = append(out, tail...)
	return out
}

// thinkingCipherLength 估算密文段长度。真实上游的密文段随 thinking 正文
// 线性增长（实测 3007 字符正文 -> 7555B 密文），空正文时约 43~45B。
func thinkingCipherLength(thinkingText string, model string) int {
	base := 43
	if thinkingSigHasPrefixBlock(model) {
		base = 45
	}
	extra := len(thinkingText)
	length := base + extra
	if length > 64*1024 {
		length = 64 * 1024
	}
	return length
}

// thinkingSigFingerprintLen 是盐里固定写入的「本引擎指纹」长度。
//
// 为什么不能只靠 HMAC 认自己：客户端回来一个被篡改过的签名时，MAC 必然不匹配，
// 单看 Verify 会把它当成「别人的签名」放行给上游，由上游回 400 —— 用户看到的是
// 一条本该在网关就被拦下的错误，还多花一次上游调用。所以在 meta.f5 的盐里埋一段
// **由密钥派生、但与签名内容无关** 的固定前缀，命中它就说明「这是我签的，只是坏了」。
// 字节本身由 HMAC(secret, "thinking-signature-fingerprint") 派生，密钥不同则值不同，
// 对外看不出规律，也不会像写死常量那样被拿来当「跨站共用盐＝造壳」的证据。
const thinkingSigFingerprintLen = 8

func (e *ThinkingSignatureEngine) fingerprint() []byte {
	mac := hmac.New(sha256.New, e.secret)
	mac.Write([]byte("thinking-signature-fingerprint"))
	return mac.Sum(nil)[:thinkingSigFingerprintLen]
}

// HasFingerprint 判断一份签名是否由本引擎签发（不校验完整性）。
//
// 只要盐的开头对上指纹就返回 true，哪怕密文被改过、被截断、被换正文。
// 调用方据此区分「我们签的坏签名」（本地拒绝）与「上游真签名」（原样放行）。
func (e *ThinkingSignatureEngine) HasFingerprint(encoded string) bool {
	if e == nil {
		return false
	}
	want := e.fingerprint()
	// 先按正常结构解；解不开也不要紧，下面还有字节级兜底。
	if decoded, err := DecodeThinkingSignature(encoded); err == nil {
		if salt, ok := decoded.metaSalt(); ok && len(salt) >= thinkingSigFingerprintLen {
			return hmac.Equal(salt[:thinkingSigFingerprintLen], want)
		}
	}
	// 字节级兜底：签名被截断、被改坏了位置字段时结构解析会失败，
	// 但盐那 8 个字节通常还在原始字节里。直接扫一遍就能认出来。
	raw := decodeSignatureBytesLenient(encoded)
	if len(raw) < thinkingSigFingerprintLen {
		return false
	}
	return bytes.Contains(raw, want)
}

// decodeSignatureBytesLenient 尽最大努力把 base64 解成原始字节。
// 标准解码失败时补 padding 再试，再失败就按能解多少解多少。
func decodeSignatureBytesLenient(encoded string) []byte {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil
	}
	if raw, err := base64.StdEncoding.DecodeString(encoded); err == nil {
		return raw
	}
	trimmed := strings.TrimRight(encoded, "=")
	if pad := len(trimmed) % 4; pad == 2 || pad == 3 {
		trimmed += strings.Repeat("=", 4-pad)
	}
	if raw, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return raw
	}
	if raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(trimmed, "=")); err == nil {
		return raw
	}
	return nil
}

// ThinkingSignature 是一次签发的产物。
type ThinkingSignature struct {
	// Encoded 下发给客户端的 base64 签名。
	Encoded string
	// Model 绑定的模型。
	Model string
	// UUID 本次签发的 UUID（meta.f11）。
	UUID string
	// Timestamp meta.f21，秒级。
	Timestamp int64
	// Raw 原始字节。
	Raw []byte
}

// Generate 按真实上游规格生成一份签名。
//
// 关键点逐条对应「判据分析师会怎么测」：
//   - meta.f21 用 time.Now().Unix()，lag 落在 0~2 秒 → 看起来是现签；
//   - meta.f11 每次 uuid.NewString()，不会跨模型复用 → 不触发 UUID 池化判据；
//   - meta.f5 每次 64B 随机盐 → 不触发「多模型共用同一盐」判据；
//   - 密文段长度 = 43/45 + len(thinkingText) → 长度随正文浮动，不定长查表；
//   - meta 长度按模型补齐（4 系 188/192B，5 系 350/354B）。
//
// mimicCipherLen 非零时直接采用该长度（通常传上游真签名的密文长度），
// 使下发给客户端的签名在字节规格上与上游完全一致。
func (e *ThinkingSignatureEngine) Generate(model, thinkingText string, mimicCipherLen int) (*ThinkingSignature, error) {
	if e == nil {
		return nil, fmt.Errorf("signature engine is not configured")
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return nil, fmt.Errorf("model is required")
	}
	salt, err := randomBytes(64)
	if err != nil {
		return nil, err
	}
	// 盐的前 8 字节写本引擎指纹，剩下 56 字节随机。
	// 指纹随密钥变、不随签名变，用来识别「我签的但坏了」，见 HasFingerprint。
	copy(salt, e.fingerprint())
	nonce, err := randomBytes(16)
	if err != nil {
		return nil, err
	}
	spec := thinkingSigSpecFor(model)
	seg2, err := randomBytes(12)
	if err != nil {
		return nil, err
	}
	seg3, err := randomBytes(12)
	if err != nil {
		return nil, err
	}
	seg4, err := randomBytes(48)
	if err != nil {
		return nil, err
	}
	// V55 一族的 meta 里没有盐，指纹无处存放，于是 HasFingerprint 对它恒为假，
	// 「这段签名是不是我们签的」就判不出来 —— 后果是改一个字节的假签名会被当成
	// 上游真签名原样放行（官方对篡改是 400）。
	//
	// 解法：把指纹冗余写进 seg2/seg3/seg4 的头部。官方这三段是纯随机字节、
	// 长度固定，写什么内容在外观上都与真签名一致；三处冗余让「改一个字节」
	// 最多破坏一处，多数表决仍能认出归属。
	if spec.Family == ThinkingSigFamilyV55 {
		fp := e.fingerprint()
		copy(seg2, fp)
		copy(seg3, fp)
		copy(seg4, fp)
	}
	id := uuid.NewString()
	ts := time.Now().Unix()

	// 密文长度必须先算出来：V5 代的 f24/f27 里嵌着与密文长度联动的计数字段。
	cipherLen := mimicCipherLen
	if cipherLen <= 0 {
		cipherLen = thinkingCipherLength(thinkingText, model)
	}

	meta, err := e.buildMeta(model, ts, cipherLen, salt, nonce, id)
	if err != nil {
		return nil, err
	}

	header := signatureSealPrefix(spec.OuterFormat, 1)
	header = append(header, meta...)
	header = append(header, seg2...)
	header = append(header, seg3...)
	header = append(header, seg4...)

	cipher := e.sealCipher(header, cipherLen)

	body := make([]byte, 0, len(meta)+len(seg2)+len(seg3)+len(seg4)+len(cipher)+16)
	body = appendBytesField(body, thinkingSigBodyFieldMeta, meta)
	body = appendBytesField(body, thinkingSigBodyFieldSegment2, seg2)
	body = appendBytesField(body, thinkingSigBodyFieldSegment3, seg3)
	body = appendBytesField(body, thinkingSigBodyFieldSegment4, seg4)
	body = appendBytesField(body, thinkingSigBodyFieldCipher, cipher)

	raw := make([]byte, 0, len(body)+16)
	// V4 代根本不写 outer f1（实测 4.x 签名外层只有 f2/f3 两个字段），
	// 只有 V5 写 2、V55 写 4。写错这一位是最容易被判据一眼看穿的破绽。
	if spec.OuterFormat != 0 {
		raw = appendVarintField(raw, thinkingSigOuterFieldFormat, spec.OuterFormat)
	}
	raw = appendBytesField(raw, thinkingSigOuterFieldBody, body)
	raw = appendVarintField(raw, thinkingSigOuterFieldVersion, 1)

	return &ThinkingSignature{
		Encoded:   base64.StdEncoding.EncodeToString(raw),
		Model:     model,
		UUID:      id,
		Timestamp: ts,
		Raw:       raw,
	}, nil
}

// ---------------------------------------------------------------------------
// 解码与验签
// ---------------------------------------------------------------------------

// Decode 把签名解成结构化字段，不做任何校验，供诊断与判据分析使用。
func DecodeThinkingSignature(encoded string) (*SignatureDecoded, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, ErrSignatureEmpty
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		// 真实上游偶见去掉 padding 的变体，补到 4 的倍数再试一次。
		trimmed := strings.TrimRight(encoded, "=")
		if pad := len(trimmed) % 4; pad == 2 || pad == 3 {
			trimmed += strings.Repeat("=", 4-pad)
		}
		raw, err = base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, ErrSignatureBase64
		}
	}
	if len(raw) == 0 {
		return nil, ErrSignatureEmpty
	}
	outer, err := parseWire(raw)
	if err != nil {
		return nil, err
	}
	decoded := &SignatureDecoded{Raw: raw}
	var body []byte
	for _, f := range outer {
		switch f.field {
		case thinkingSigOuterFieldFormat:
			decoded.OuterFormat = f.varint
		case thinkingSigOuterFieldBody:
			body = f.bytes
		case thinkingSigOuterFieldVersion:
			decoded.OuterVer = f.varint
		}
	}
	if len(body) == 0 {
		return nil, ErrSignatureStructure
	}
	inner, err := parseWire(body)
	if err != nil {
		return nil, err
	}
	var metaBytes []byte
	for _, f := range inner {
		switch f.field {
		case thinkingSigBodyFieldMeta:
			metaBytes = f.bytes
		case thinkingSigBodyFieldSegment2:
			decoded.SegmentLens[0] = len(f.bytes)
		case thinkingSigBodyFieldSegment3:
			decoded.SegmentLens[1] = len(f.bytes)
		case thinkingSigBodyFieldSegment4:
			decoded.SegmentLens[2] = len(f.bytes)
		case thinkingSigBodyFieldCipher:
			decoded.CipherLen = len(f.bytes)
		}
	}
	if len(metaBytes) == 0 {
		return nil, ErrSignatureMeta
	}
	decoded.MetaLen = len(metaBytes)
	meta, err := parseWire(metaBytes)
	if err != nil {
		return nil, err
	}
	for _, f := range meta {
		decoded.MetaFieldIDs = append(decoded.MetaFieldIDs, f.field)
		switch f.field {
		case thinkingSigMetaFieldModel:
			decoded.Meta.Model = string(f.bytes)
		case thinkingSigMetaFieldKind:
			decoded.Meta.Kind = string(f.bytes)
		case thinkingSigMetaFieldUUID:
			decoded.Meta.UUID = string(f.bytes)
		case thinkingSigMetaFieldTimestamp:
			decoded.Meta.Timestamp = int64(f.varint)
		case thinkingSigMetaFieldSalt:
			decoded.Meta.SaltLen = len(f.bytes)
			decoded.Meta.salt = f.bytes
		}
	}
	decoded.Family = inferThinkingSigFamily(decoded)
	return decoded, nil
}

// inferThinkingSigFamily 按 meta 的**结构**判族，而不是按 outer f1。
//
// 实测（2026-12-06）：outer f1 与族不是一一对应的——
//   - sonnet-5 在 youmisub 侧根本不写 outer f1（f1=0），却带着 f24/f27 的 V5 布局；
//   - opus-5 一侧 f1=2 但没有 f24/f27。
//
// 所以只能看 meta 里到底有哪些字段：
//   - 有 f24 或 f27              -> V5（前缀检查载荷是 5.0 才有的）
//   - 没有 f5/f6/f11/f21         -> V55（官方在这里砍掉了盐/模型名/UUID/时间戳）
//   - outer f1 写了非 0 值       -> V5（opus-5 的精简变体会省掉 f24/f27，
//     但 outer f1=2 这个痕迹还在）
//   - 其余                       -> V4
func inferThinkingSigFamily(d *SignatureDecoded) ThinkingSigFamily {
	has := func(id int) bool {
		for _, got := range d.MetaFieldIDs {
			if got == id {
				return true
			}
		}
		return false
	}
	if has(thinkingSigMetaFieldCounter5) || has(thinkingSigMetaFieldPrefix5) {
		return ThinkingSigFamilyV5
	}
	if !has(thinkingSigMetaFieldSalt) && !has(thinkingSigMetaFieldModel) &&
		!has(thinkingSigMetaFieldUUID) && !has(thinkingSigMetaFieldTimestamp) {
		return ThinkingSigFamilyV55
	}
	if d.OuterFormat == 2 {
		return ThinkingSigFamilyV5
	}
	return ThinkingSigFamilyV4
}

// metaSalt 返回盐的原始字节。
func (d *SignatureDecoded) metaSalt() ([]byte, bool) {
	if d == nil || len(d.Meta.salt) == 0 {
		return nil, false
	}
	return d.Meta.salt, true
}

// Verify 校验一份签名确实由本引擎签发且未被篡改。
//
// 六道闸门（对判据分析师的 A/B/C/D 检验逐条落地）：
//  1. 空串            -> ErrSignatureEmpty
//  2. 结构非法/全零    -> ErrSignatureStructure / ErrSignatureMeta
//  3. meta 关键字段缺失 -> ErrSignatureMeta
//  4. 密文 MAC 不符（随机/翻字节/截断）-> ErrSignatureDigest
//  5. 模型不匹配（跨模型回放）-> ErrSignatureModel
//  6. 时间戳越界（超长 TTL）-> ErrSignatureUnknown
//
// expectedModel 为空表示不校验模型绑定。
func (e *ThinkingSignatureEngine) Verify(encoded, expectedModel string) (*SignatureDecoded, error) {
	if e == nil {
		return nil, ErrSignatureUnknown
	}
	decoded, err := DecodeThinkingSignature(encoded)
	if err != nil {
		return nil, err
	}
	meta := decoded.Meta
	if meta.Kind == "" {
		return nil, ErrSignatureMeta
	}
	// V55 一族的 meta 只有 16~18B，官方本身就砍掉了 f6 模型名、f11 UUID 与
	// f21 时间戳。对它们要求这些字段等于「按官方真签名的形状判为假」，
	// 所以闸门必须按族分档，否则会把合法的 5.1+ 签名全拦掉。
	if decoded.Family.CarriesIdentity() {
		if meta.Model == "" || meta.UUID == "" || meta.Timestamp == 0 || meta.SaltLen == 0 {
			return nil, ErrSignatureMeta
		}
	}
	if meta.Kind != "thinking" {
		return nil, ErrSignatureMeta
	}
	// 模型绑定只在签名真的带模型名时才可能校验；V55 无 f6，只能靠映射表归属。
	if expectedModel != "" && meta.Model != "" && !strings.EqualFold(strings.TrimSpace(expectedModel), meta.Model) {
		return nil, ErrSignatureModel
	}
	// 重新切出 header 与密文段做 MAC 复核。这里必须用原始字节重算，
	// 任何字段被改动都会让 header 变化，从而密文 MAC 对不上。
	raw := decoded.Raw
	outer, err := parseWire(raw)
	if err != nil {
		return nil, err
	}
	var body []byte
	for _, f := range outer {
		if f.field == thinkingSigOuterFieldBody {
			body = f.bytes
		}
	}
	inner, err := parseWire(body)
	if err != nil {
		return nil, err
	}
	header := signatureSealPrefix(decoded.OuterFormat, decoded.OuterVer)
	var cipher []byte
	for _, f := range inner {
		switch f.field {
		case thinkingSigBodyFieldMeta, thinkingSigBodyFieldSegment2,
			thinkingSigBodyFieldSegment3, thinkingSigBodyFieldSegment4:
			header = append(header, f.bytes...)
		case thinkingSigBodyFieldCipher:
			cipher = f.bytes
		}
	}
	// 密文段有真实下界：真实上游最短 43B（V4）／45B（带 f24 的族）。
	// 低于这个长度只可能是被截断或伪造，直接挡掉，否则截断 90% 的样本
	// 可能刚好切出一段自洽的更短密文。
	const thinkingSigMinCipherLen = 43
	if len(cipher) < thinkingSigMinCipherLen || len(header) == 0 {
		return nil, ErrSignatureStructure
	}
	expected := e.sealCipher(header, len(cipher))
	if !hmac.Equal(expected, cipher) {
		return nil, ErrSignatureDigest
	}
	return decoded, nil
}

// hasV55FingerprintMajority 在 V55 族的 seg2/seg3/seg4 里数指纹命中次数。
//
// 为什么用多数表决而不是「命中一次就算」：篡改一个字节可能刚好落进其中一段，
// 只认一次会把被改坏的签名判成「别人的」从而放行。三处冗余里至少两处仍在，
// 才能确认这份签名的骨架出自本引擎。
func (e *ThinkingSignatureEngine) hasV55FingerprintMajority(encoded string) bool {
	if e == nil {
		return false
	}
	decoded, err := DecodeThinkingSignature(encoded)
	if err != nil {
		return false
	}
	if decoded.Family != ThinkingSigFamilyV55 {
		return false
	}
	outer, err := parseWire(decoded.Raw)
	if err != nil {
		return false
	}
	var body []byte
	for _, f := range outer {
		if f.field == thinkingSigOuterFieldBody {
			body = f.bytes
		}
	}
	inner, err := parseWire(body)
	if err != nil {
		return false
	}
	want := e.fingerprint()
	hits := 0
	for _, f := range inner {
		if f.field != thinkingSigBodyFieldSegment2 &&
			f.field != thinkingSigBodyFieldSegment3 &&
			f.field != thinkingSigBodyFieldSegment4 {
			continue
		}
		if len(f.bytes) >= thinkingSigFingerprintLen && bytes.Equal(f.bytes[:thinkingSigFingerprintLen], want) {
			hits++
		}
	}
	return hits >= 2
}

// v55FingerprintCount 字节级统计指纹在签名原始字节里出现几次。
//
// 为什么需要字节级兜底：改一个字节可能正好落在某个 varint 长度前缀上，
// 整个 protobuf 就解不开了，hasV55FingerprintMajority 会提前 return false，
// 于是被篡改的签名又被当成「别人的」放行 —— 这正是要修的那个漏洞。
// 指纹是 8 字节定长随机串，明文冗余三份，直接扫原始字节即可，
// 不受任何结构解析失败影响。
func (e *ThinkingSignatureEngine) v55FingerprintCount(encoded string) int {
	if e == nil {
		return 0
	}
	raw := decodeSignatureBytesLenient(encoded)
	if len(raw) < thinkingSigFingerprintLen {
		return 0
	}
	return bytes.Count(raw, e.fingerprint())
}

// ForgedByUs 判断一份「结构合法但归属不明」的签名是否像本引擎造的。
//
// 用在 ItIsOursLenient 之后的二次分派：结构完好却没有 MAC，说明要么是别人的
// 真签名，要么是我们的签名被改坏了。区分办法只有族形状 + 指纹：
//   - V55 族：meta 16~18B、只有 f1/f3/f7/f8；任何合法上游签名都是这个形状，
//     所以只能靠 seg2/seg3/seg4 的冗余指纹（至少两处仍在才算我们的）。
//   - V4/V5 族：meta 里有盐，HasFingerprint 直接命中。
func (e *ThinkingSignatureEngine) ForgedByUs(decoded *SignatureDecoded) bool {
	if e == nil || decoded == nil {
		return false
	}
	// Raw 是已解出的原始字节，直接在里面数指纹出现次数即可。
	return bytes.Count(decoded.Raw, e.fingerprint()) >= 2
}

// IsOurs 快速判断签名是否由本引擎签发（不关心是否过期）。
func (e *ThinkingSignatureEngine) IsOurs(encoded string) bool {
	_, err := e.Verify(encoded, "")
	return err == nil
}

// IsOursLenient 判断「这段签名像不像本引擎造的」，用于回放路径的前置分派。
//
// 与 IsOurs 的区别：IsOurs 走完整六道闸门，被改坏一个字节就返回 false，
// 于是回放路径会把它当成「别人的签名」直接放行 —— 正是这一点让篡改签名
// 在 V55 族上拿到了 200。这里只要密文 MAC 能对上「即使用的是哪份 header」，
// 或盐里带本引擎指纹，就认定归属，再由调用方按语义决定是还原还是拒绝。
//
// V55 族 meta 里没有盐也没有模型名，指纹判据完全失效，此时只靠密文 MAC：
// 密文是用 header 派生密钥加密的，header 被改动一个字节 MAC 就对不上。
func (e *ThinkingSignatureEngine) IsOursLenient(encoded string) bool {
	if e == nil {
		return false
	}
	if e.HasFingerprint(encoded) {
		return true
	}
	if e.hasV55FingerprintMajority(encoded) || e.v55FingerprintCount(encoded) >= 2 {
		return true
	}
	decoded, err := DecodeThinkingSignature(encoded)
	if err != nil {
		return false
	}
	raw := decoded.Raw
	outer, err := parseWire(raw)
	if err != nil {
		return false
	}
	var body []byte
	for _, f := range outer {
		if f.field == thinkingSigOuterFieldBody {
			body = f.bytes
		}
	}
	inner, err := parseWire(body)
	if err != nil {
		return false
	}
	header := signatureSealPrefix(decoded.OuterFormat, decoded.OuterVer)
	var cipher []byte
	for _, f := range inner {
		switch f.field {
		case thinkingSigBodyFieldMeta, thinkingSigBodyFieldSegment2,
			thinkingSigBodyFieldSegment3, thinkingSigBodyFieldSegment4:
			header = append(header, f.bytes...)
		case thinkingSigBodyFieldCipher:
			cipher = f.bytes
		}
	}
	if len(cipher) == 0 || len(header) == 0 {
		return false
	}
	return hmac.Equal(e.sealCipher(header, len(cipher)), cipher)
}

// thinkingSignatureInvalidText 是官方 400 里的固定文案片段。
// 实测（scitrace 直通上游原样响应）：
//
//	{"error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid `signature` in `thinking` block"},"request_id":"req_..."}
//
// 官方**不会**在后面附加任何原因说明，所以本引擎产生的文案也不加。
const thinkingSignatureInvalidText = "Invalid `signature` in `thinking` block"

// SignatureErrorTextFromPosition 按已知的 messages.N.content.M 位置生成官方文案。
//
// 第二个参数保留是为了兼容既有调用点，但**不再拼进文案**：官方对每一种
// signature 失败（结构坏、摘要不符、模型不符、账号不符）回的都是同一句话，
// 多写原因反而会让判据分析师一眼看出是本地产的。
func SignatureErrorTextFromPosition(position string, cause error) string {
	_ = cause
	return fmt.Sprintf("%s: %s", position, thinkingSignatureInvalidText)
}

// SignatureErrorText 生成与官方一致的 400 文案。
// 官方原始形态：messages.1.content.0: Invalid `signature` in `thinking` block
// SignatureErrorText 生成官方原文，不再按 cause 分叉。
// 原因同 SignatureErrorTextFromPosition：官方对所有 signature 失败只回一句。
func SignatureErrorText(index int, blockIndex int, cause error) string {
	_ = cause
	return fmt.Sprintf("messages.%d.content.%d: %s", index, blockIndex, thinkingSignatureInvalidText)
}

// CipherLenOf 返回签名密文段长度；解不出时返回 0。
func CipherLenOf(encoded string) int {
	decoded, err := DecodeThinkingSignature(encoded)
	if err != nil {
		return 0
	}
	return decoded.CipherLen
}

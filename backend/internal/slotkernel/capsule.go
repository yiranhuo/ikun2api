package slotkernel

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrCapsulePlaceholder 表示读到的是占位胶囊（profiles/<version>.json 里
// {"_placeholder": true}）—— 真数据要靠未来阶段从真机抓包里导出。
var ErrCapsulePlaceholder = errors.New("slotkernel: identity capsule is a placeholder")

// TLSProfile 描述一个版本的客户端 TLS 指纹（JA3/JA4 级别字段留给后续阶段。
// M1 只保存、不发送）。
type TLSProfile struct {
	// Profile 是 uTLS profile 名（如 "Chrome_120"）或 "claude-cli/2.1.353" 之类的自定名。
	Profile string `json:"profile,omitempty"`
	// JA3 是对应 ClientHello 的 JA3 文本（可选）。
	JA3 string `json:"ja3,omitempty"`
	// ALPN 是 ClientHello 里的 ALPN 列表。
	ALPN []string `json:"alpn,omitempty"`
	// H2 为 true 表示使用 HTTP/2。
	H2 bool `json:"h2,omitempty"`
}

// IdentityCapsule 是「真 Claude Code 进程出站时会带的身份面」的只读快照：
// 头部值（UA、x-app、x-stainless-*、anthropic-beta、x-claude-1p-request-class…）
// 与 TLS 指纹名。M1 只做装载与校验，不参与任何转发（后续 M2+ 的槽内核对照用）。
type IdentityCapsule struct {
	Version     string            `json:"version"`
	Headers     map[string]string `json:"headers"`
	TLS         TLSProfile        `json:"tls"`
	Fingerprint string            `json:"fingerprint,omitempty"`
}

type capsuleEnvelope struct {
	Placeholder bool `json:"_placeholder"`
}

// LoadIdentityCapsule 读取 profiles/<version>.json。
// 占位文件（{"_placeholder": true}）返回 ErrCapsulePlaceholder；
// 未知字段/缺 version 返回 error。
func LoadIdentityCapsule(path string) (*IdentityCapsule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("slotkernel: read capsule %s: %w", filepath.Base(path), err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("slotkernel: empty capsule file")
	}
	var probe capsuleEnvelope
	if err := DecodeStrict(data, &probe); err == nil && probe.Placeholder {
		return nil, ErrCapsulePlaceholder
	}
	// 先尝试按占位解码（只有 _placeholder 一个键）。上面若失败会走正式解码。
	var capsule IdentityCapsule
	if err := DecodeStrict(data, &capsule); err != nil {
		return nil, fmt.Errorf("slotkernel: decode capsule: %w", err)
	}
	if capsule.Version == "" {
		return nil, errors.New("slotkernel: capsule missing version")
	}
	if capsule.Headers == nil {
		capsule.Headers = map[string]string{}
	}
	return &capsule, nil
}

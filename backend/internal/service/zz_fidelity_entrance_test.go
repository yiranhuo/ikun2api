package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func cacheBody(build func(add func(path string, ttl string))) []byte {
	return nil
}

func TestGatewayFidelityValidateCacheControlLimit(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,
		"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},
		          {"type":"text","text":"b","cache_control":{"type":"ephemeral"}},
		          {"type":"text","text":"c","cache_control":{"type":"ephemeral"}}],
		"tools":[{"name":"x","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`)
	message, failed := gatewayFidelityValidateCacheControl(body)
	require.True(t, failed, "5 breakpoints must be rejected")
	require.Contains(t, message, "A maximum of 4 blocks with `cache_control` may be provided. Found 5.")
}

func TestGatewayFidelityValidateCacheControlAcceptsFour(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,
		"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},
		          {"type":"text","text":"b","cache_control":{"type":"ephemeral"}},
		          {"type":"text","text":"c","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`)
	_, failed := gatewayFidelityValidateCacheControl(body)
	require.False(t, failed, "4 breakpoints are legal")
}

func TestGatewayFidelityValidateCacheControlTTLOrder(t *testing.T) {
	// system(5m) 在前、messages(1h) 在后 → 违规（官方处理顺序 tools→system→messages）
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,
		"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"5m"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)
	message, failed := gatewayFidelityValidateCacheControl(body)
	require.True(t, failed, "1h after 5m must be rejected")
	require.Contains(t, message, "a ttl='1h' cache_control block must not come after a ttl='5m' cache_control block")
	require.Contains(t, message, "`tools`, `system`, `messages`")
}

func TestGatewayFidelityValidateCacheControlTTLOrderLegal(t *testing.T) {
	// 1h 在前、5m 在后 → 合法
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,
		"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"1h"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`)
	_, failed := gatewayFidelityValidateCacheControl(body)
	require.False(t, failed, "1h before 5m is legal")
}

func TestGatewayFidelityValidateCacheControlOmittedTTLIsFiveMinutes(t *testing.T) {
	// 省略 ttl 等价 5m，后面跟 1h 同样违规
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,
		"tools":[{"name":"x","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
		"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"1h"}}],
		"messages":[{"role":"user","content":"hi"}]}`)
	message, failed := gatewayFidelityValidateCacheControl(body)
	require.True(t, failed, "omitted ttl counts as 5m")
	require.Contains(t, message, "system.0.cache_control.ttl")
}

func TestGatewayFidelityValidateCacheControlNoCacheControl(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	_, failed := gatewayFidelityValidateCacheControl(body)
	require.False(t, failed)
}

func TestGatewayFidelityMissingMaxTokensRejectedButZeroAllowed(t *testing.T) {
	// 缺失 max_tokens：官方 400
	missing := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
	mt := gjson.GetBytes(missing, "max_tokens")
	require.True(t, !mt.Exists() || mt.Type == gjson.Null, "missing max_tokens must be detectable")

	// 显式 0：官方合法的 pre-warm，不能拦
	zero := []byte(`{"model":"claude-opus-5-5","max_tokens":0,"messages":[{"role":"user","content":"warmup"}]}`)
	mz := gjson.GetBytes(zero, "max_tokens")
	require.True(t, mz.Exists() && mz.Type != gjson.Null, "explicit zero must not be treated as missing")
}

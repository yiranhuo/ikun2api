//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
)

// TestThinkingSignatureGroupAllowed 白名单语义：空 = 全部，非空 = 只放行命中项。
func TestThinkingSignatureGroupAllowed(t *testing.T) {
	ctxWithGroup := func(id int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.Group, &Group{ID: id})
	}

	cases := []struct {
		name     string
		groupIDs []int64
		ctx      context.Context
		want     bool
	}{
		{"空白名单放行全部分组", nil, ctxWithGroup(7), true},
		{"空白名单放行无分组请求", []int64{}, context.Background(), true},
		{"命中白名单", []int64{3, 7, 9}, ctxWithGroup(7), true},
		{"未命中白名单", []int64{3, 9}, ctxWithGroup(7), false},
		{"白名单非空但 ctx 无分组", []int64{3}, context.Background(), false},
		{"白名单非空但分组为零值", []int64{3}, ctxWithGroup(0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := thinkingSignatureGroupAllowed(tc.ctx, tc.groupIDs); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

// TestNormalizeThinkingSignatureGroupIDs 归一化：去重、剔非正、稳定排序、空转 nil。
func TestNormalizeThinkingSignatureGroupIDs(t *testing.T) {
	got := normalizeThinkingSignatureGroupIDs([]int64{5, 0, -1, 3, 5, 9})
	want := []int64{3, 5, 9}
	if len(got) != len(want) {
		t.Fatalf("len(got)=%d want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if got := normalizeThinkingSignatureGroupIDs(nil); got != nil {
		t.Fatalf("nil 应归一化为 nil，得到 %v", got)
	}
	if got := normalizeThinkingSignatureGroupIDs([]int64{}); got != nil {
		t.Fatalf("空切片应归一化为 nil，得到 %v", got)
	}
	if got := normalizeThinkingSignatureGroupIDs([]int64{0, -3}); got != nil {
		t.Fatalf("全非法应归一化为 nil，得到 %v", got)
	}
}

// TestThinkingSignatureRewriteActiveHonorsGroupWhitelist 端到端：开关 + 分组白名单。
func TestThinkingSignatureRewriteActiveHonorsGroupWhitelist(t *testing.T) {
	secret := "11" + "2233445566778899aabbccddeeff0011" + "2233445566778899aabbccddeeff0011"

	svcWith := func(groupIDs []int64) *GatewayService {
		settings := DefaultThinkingSignatureEngineSettings()
		settings.Enabled = true
		settings.Mode = ThinkingSignatureModeRewrite
		settings.Secret = secret
		settings.GroupIDs = groupIDs
		return &GatewayService{
			settingService: &SettingService{
				settingRepo: newThinkingSignatureMemorySettingRepo(t, SettingKeyThinkingSignatureEngine, settings),
			},
		}
	}
	ctxWithGroup := func(id int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.Group, &Group{ID: id})
	}

	if !svcWith(nil).thinkingSignatureRewriteActive(ctxWithGroup(42)) {
		t.Fatal("白名单为空时应全部分组生效")
	}
	if !svcWith([]int64{42}).thinkingSignatureRewriteActive(ctxWithGroup(42)) {
		t.Fatal("命中所选分组时应生效")
	}
	if svcWith([]int64{42}).thinkingSignatureRewriteActive(ctxWithGroup(43)) {
		t.Fatal("未命中分组时不该生效")
	}
}

// TestThinkingSignatureRewriteActiveRequiresEnabled 关掉引擎时分组白名单不再影响结果。
func TestThinkingSignatureRewriteActiveRequiresEnabled(t *testing.T) {
	settings := DefaultThinkingSignatureEngineSettings()
	settings.Enabled = false
	settings.Mode = ThinkingSignatureModeRewrite
	svc := &GatewayService{
		settingService: &SettingService{
			settingRepo: newThinkingSignatureMemorySettingRepo(t, SettingKeyThinkingSignatureEngine, settings),
		},
	}
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{ID: 1})
	if svc.thinkingSignatureRewriteActive(ctx) {
		t.Fatal("enabled=false 时不该生效")
	}
}

// TestNewThinkingSignatureRewriteStateHonorsGroupWhitelist 守住一个曾经漏掉的入口：
// newThinkingSignatureRewriteState 是流式 / 非流式 / 原生三条出方向路径的公共构造函数，
// 分组判定只写在 thinkingSignatureRewriteActive 里时，这里会绕过白名单直接换签。
func TestNewThinkingSignatureRewriteStateHonorsGroupWhitelist(t *testing.T) {
	secret := "11" + "2233445566778899aabbccddeeff0011" + "2233445566778899aabbccddeeff0011"
	svcWith := func(groupIDs []int64) *GatewayService {
		settings := DefaultThinkingSignatureEngineSettings()
		settings.Enabled = true
		settings.Mode = ThinkingSignatureModeRewrite
		settings.Secret = secret
		settings.GroupIDs = groupIDs
		return &GatewayService{
			settingService: &SettingService{
				settingRepo: newThinkingSignatureMemorySettingRepo(t, SettingKeyThinkingSignatureEngine, settings),
			},
		}
	}
	ctxWithGroup := func(id int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.Group, &Group{ID: id})
	}
	if state := svcWith([]int64{42}).newThinkingSignatureRewriteState(ctxWithGroup(42), "claude-opus-4-8"); state == nil {
		t.Fatal("命中白名单时应该构造换签状态机")
	}
	if state := svcWith([]int64{42}).newThinkingSignatureRewriteState(ctxWithGroup(43), "claude-opus-4-8"); state != nil {
		t.Fatal("未命中白名单时不该构造换签状态机（否则出方向照旧换签）")
	}
	if state := svcWith(nil).newThinkingSignatureRewriteState(context.Background(), "claude-opus-4-8"); state == nil {
		t.Fatal("白名单为空时应全部分组生效")
	}
}

//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/ctxkey"
)

// TestThinkingSignatureGroupAllowed 生效范围语义：显式全开 = 全部，
// 否则只放行名单命中项，名单为空 = 谁都不放行。
func TestThinkingSignatureGroupAllowed(t *testing.T) {
	ctxWithGroup := func(id int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.Group, &Group{ID: id})
	}

	cases := []struct {
		name      string
		allGroups bool
		groupIDs  []int64
		ctx       context.Context
		want      bool
	}{
		{"全开时放行任意分组", true, nil, ctxWithGroup(7), true},
		{"全开时放行无分组请求", true, nil, context.Background(), true},
		{"全开时忽略名单内容", true, []int64{3}, ctxWithGroup(7), true},
		{"命中白名单", false, []int64{3, 7, 9}, ctxWithGroup(7), true},
		{"未命中白名单", false, []int64{3, 9}, ctxWithGroup(7), false},
		{"白名单非空但 ctx 无分组", false, []int64{3}, context.Background(), false},
		{"白名单非空但分组为零值", false, []int64{3}, ctxWithGroup(0), false},
		// 这条是本次收紧的核心：老版本这里返回 true，等于「清空分组保存 = 全站换签」。
		{"名单为空且未显式全开", false, nil, ctxWithGroup(7), false},
		{"名单为空切片且未显式全开", false, []int64{}, ctxWithGroup(7), false},
		{"名单为空且请求无分组", false, nil, context.Background(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := thinkingSignatureGroupAllowed(tc.ctx, tc.allGroups, tc.groupIDs); got != tc.want {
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

	svcWith := func(allGroups bool, groupIDs []int64) *GatewayService {
		settings := DefaultThinkingSignatureEngineSettings()
		settings.Enabled = true
		settings.Mode = ThinkingSignatureModeRewrite
		settings.Secret = secret
		settings.AllGroups = allGroups
		settings.GroupIDs = groupIDs
		return &GatewayService{
			settingService: &SettingService{
				// 必须显式落盘 all_groups 字段：缺字段时读回来的兼容逻辑会把
				// 「名单为空」回填成全开，那样就测不出新语义了。
				settingRepo: newThinkingSignatureExplicitSettingRepo(t, SettingKeyThinkingSignatureEngine, settings),
			},
		}
	}
	ctxWithGroup := func(id int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.Group, &Group{ID: id})
	}

	if !svcWith(true, nil).thinkingSignatureRewriteActive(ctxWithGroup(42)) {
		t.Fatal("显式全开时应全部分组生效")
	}
	if !svcWith(false, []int64{42}).thinkingSignatureRewriteActive(ctxWithGroup(42)) {
		t.Fatal("命中所选分组时应生效")
	}
	if svcWith(false, []int64{42}).thinkingSignatureRewriteActive(ctxWithGroup(43)) {
		t.Fatal("未命中分组时不该生效")
	}
	// 注意：这里必须显式写 all_groups=false。夹具落库的 JSON 若整个缺 all_groups
	// 字段，读回来会按老配置兼容回填成 true（老语义 = 名单空即全站生效）。
	if svcWith(false, nil).thinkingSignatureRewriteActive(ctxWithGroup(42)) {
		t.Fatal("既没全开也没选分组时不该生效（清空选择 ≠ 全开）")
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
	svcWith := func(allGroups bool, groupIDs []int64) *GatewayService {
		settings := DefaultThinkingSignatureEngineSettings()
		settings.Enabled = true
		settings.Mode = ThinkingSignatureModeRewrite
		settings.Secret = secret
		settings.AllGroups = allGroups
		settings.GroupIDs = groupIDs
		return &GatewayService{
			settingService: &SettingService{
				// 必须显式落盘 all_groups 字段：缺字段时读回来的兼容逻辑会把
				// 「名单为空」回填成全开，那样就测不出新语义了。
				settingRepo: newThinkingSignatureExplicitSettingRepo(t, SettingKeyThinkingSignatureEngine, settings),
			},
		}
	}
	ctxWithGroup := func(id int64) context.Context {
		return context.WithValue(context.Background(), ctxkey.Group, &Group{ID: id})
	}
	if state := svcWith(false, []int64{42}).newThinkingSignatureRewriteState(ctxWithGroup(42), "claude-opus-4-8"); state == nil {
		t.Fatal("命中白名单时应该构造换签状态机")
	}
	if state := svcWith(false, []int64{42}).newThinkingSignatureRewriteState(ctxWithGroup(43), "claude-opus-4-8"); state != nil {
		t.Fatal("未命中白名单时不该构造换签状态机（否则出方向照旧换签）")
	}
	if state := svcWith(true, nil).newThinkingSignatureRewriteState(context.Background(), "claude-opus-4-8"); state == nil {
		t.Fatal("显式全开时应该构造换签状态机")
	}
	if state := svcWith(false, nil).newThinkingSignatureRewriteState(ctxWithGroup(42), "claude-opus-4-8"); state != nil {
		t.Fatal("既没全开也没选分组时不该构造换签状态机（清空选择 ≠ 全开）")
	}
}

// TestThinkingSignatureLegacySettingsCompat 老配置（没有 all_groups 字段）在新代码下的行为。
//
// 老语义是「group_ids 为空 = 全部分组生效」。新语义「空 = 不换签」如果直接套到
// 老配置上，一次升级就会把线上正在生效的全站换签悄悄关掉——所以读的时候要按
// 字段是否存在来回填，而不是看零值。
func TestThinkingSignatureLegacySettingsCompat(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantAll   bool
		wantCount int
	}{
		{
			name:    "老配置且名单为空 → 视为全部分组生效",
			raw:     `{"enabled":true,"mode":"rewrite","group_ids":[]}`,
			wantAll: true,
		},
		{
			name:      "老配置且名单非空 → 只那几个分组",
			raw:       `{"enabled":true,"mode":"rewrite","group_ids":[29,1001]}`,
			wantAll:   false,
			wantCount: 2,
		},
		{
			name:    "新配置显式全开",
			raw:     `{"enabled":true,"mode":"rewrite","all_groups":true,"group_ids":[]}`,
			wantAll: true,
		},
		{
			name:      "新配置显式不全开且名单为空 → 不换签",
			raw:       `{"enabled":true,"mode":"rewrite","all_groups":false,"group_ids":[]}`,
			wantAll:   false,
			wantCount: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &SettingService{
				settingRepo: &thinkingSignatureMemorySettingRepo{
					key: SettingKeyThinkingSignatureEngine,
					raw: tc.raw,
				},
			}
			got := svc.GetThinkingSignatureEngineSettings(context.Background())
			if got.AllGroups != tc.wantAll {
				t.Fatalf("AllGroups=%v want %v", got.AllGroups, tc.wantAll)
			}
			if len(got.GroupIDs) != tc.wantCount {
				t.Fatalf("len(GroupIDs)=%d want %d (%v)", len(got.GroupIDs), tc.wantCount, got.GroupIDs)
			}
		})
	}
}

// newThinkingSignatureExplicitSettingRepo 落盘时把 all_groups 强制写出来。
//
// ThinkingSignatureEngineSettings 的 AllGroups 带 omitempty，false 会被省略，
// 读回来就走「缺字段」的兼容分支。测试新语义必须让字段真的存在。
func newThinkingSignatureExplicitSettingRepo(t *testing.T, key string, value ThinkingSignatureEngineSettings) SettingRepository {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	fields["all_groups"], _ = json.Marshal(value.AllGroups)
	merged, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("remarshal settings: %v", err)
	}
	return &thinkingSignatureMemorySettingRepo{key: key, raw: string(merged)}
}

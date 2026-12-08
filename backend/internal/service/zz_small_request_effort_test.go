package service

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// 小请求判据：只有「无 tools、无 system、messages 很小」才触发稳压。
// 真实 Claude Code 请求（1.9MB / 2883 条消息 / 251 个 tools）必须一条都不命中。
func TestIsClaudeSmallRequest(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "典型检测请求：无tools无system短消息",
			body: `{"model":"claude-opus-5-5","max_tokens":494,"messages":[{"role":"user","content":"Connectivity check: just say pong."}]}`,
			want: true,
		},
		{
			name: "带 tools 不适用",
			body: `{"model":"claude-opus-5-5","max_tokens":1024,"tools":[{"name":"get_weather","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			want: false,
		},
		{
			name: "带 system 字符串不适用",
			body: `{"model":"claude-opus-5-5","max_tokens":1024,"system":"You are Claude Code.","messages":[{"role":"user","content":"hi"}]}`,
			want: false,
		},
		{
			name: "带 system 数组不适用",
			body: `{"model":"claude-opus-5-5","max_tokens":1024,"system":[{"type":"text","text":"You are Claude Code."}],"messages":[{"role":"user","content":"hi"}]}`,
			want: false,
		},
		{
			name: "messages 过大不适用",
			body: `{"model":"claude-opus-5-5","max_tokens":1024,"messages":[{"role":"user","content":"` + strings.Repeat("x", 6000) + `"}]}`,
			want: false,
		},
		{
			name: "空 messages 不适用",
			body: `{"model":"claude-opus-5-5","max_tokens":1024,"messages":[]}`,
			want: false,
		},
		{
			name: "空 body 不适用",
			body: ``,
			want: false,
		},
		{
			name: "tools 空数组仍算小请求",
			body: `{"model":"claude-opus-5-5","max_tokens":494,"tools":[],"messages":[{"role":"user","content":"hi"}]}`,
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isClaudeSmallRequest([]byte(tc.body), defaultSmallRequestEffortCapBytes); got != tc.want {
				t.Fatalf("isClaudeSmallRequest = %v, want %v", got, tc.want)
			}
		})
	}
}

// 稳压只写 effort，不动 output_config 其它子字段；客户端显式 effort 一律尊重。
func TestApplySmallRequestEffortCap(t *testing.T) {
	t.Run("小请求补 low", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":494,"messages":[{"role":"user","content":"Say OK."}]}`)
		out, changed := applySmallRequestEffortCap(body, defaultSmallRequestEffortCapBytes)
		if !changed {
			t.Fatal("expected changed")
		}
		if got := gjson.GetBytes(out, "output_config.effort").String(); got != "low" {
			t.Fatalf("effort = %q, want low", got)
		}
	})

	t.Run("客户端显式 effort 不覆盖", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":494,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"Say OK."}]}`)
		out, changed := applySmallRequestEffortCap(body, defaultSmallRequestEffortCapBytes)
		if changed {
			t.Fatal("must not override explicit effort")
		}
		if got := gjson.GetBytes(out, "output_config.effort").String(); got != "high" {
			t.Fatalf("effort = %q, want high", got)
		}
	})

	t.Run("保留 output_config 其它子字段", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":494,"output_config":{"format":{"type":"json"}},"messages":[{"role":"user","content":"hi"}]}`)
		out, changed := applySmallRequestEffortCap(body, defaultSmallRequestEffortCapBytes)
		if !changed {
			t.Fatal("expected changed")
		}
		if got := gjson.GetBytes(out, "output_config.effort").String(); got != "low" {
			t.Fatalf("effort = %q, want low", got)
		}
		if got := gjson.GetBytes(out, "output_config.format.type").String(); got != "json" {
			t.Fatalf("format.type = %q, want json", got)
		}
	})

	t.Run("真实编程请求不碰", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"model":"claude-opus-5-5","max_tokens":64000,"system":[{"type":"text","text":"You are Claude Code."}],"tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"`)
		b.WriteString(strings.Repeat("refactor this module ", 100))
		b.WriteString(`"}]}`)
		out, changed := applySmallRequestEffortCap([]byte(b.String()), defaultSmallRequestEffortCapBytes)
		if changed {
			t.Fatal("real coding request must not be touched")
		}
		if got := gjson.GetBytes(out, "output_config.effort").String(); got != "" {
			t.Fatalf("effort = %q, want empty", got)
		}
	})

	t.Run("阈值可配", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-5-5","max_tokens":494,"messages":[{"role":"user","content":"` + strings.Repeat("y", 500) + `"}]}`)
		if _, changed := applySmallRequestEffortCap(body, 100); changed {
			t.Fatal("should not trigger with tiny threshold")
		}
		if _, changed := applySmallRequestEffortCap(body, 100000); !changed {
			t.Fatal("should trigger with large threshold")
		}
	})
}

func TestClaudeSmallRequestEffortSupported(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"claude-opus-5-5", true},
		{"claude-opus-4-8", true},
		{"claude-sonnet-5", true},
		{"claude-haiku-5-5", true},
		{"claude-fable-5-2", true},
		{"claude-haiku-4-5", false},
		{"claude-haiku-4-5-20251001", false},
		{"claude-3-5-haiku-20241022", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := claudeSmallRequestEffortSupported(tc.model); got != tc.want {
			t.Fatalf("claudeSmallRequestEffortSupported(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestApplySmallRequestEffortCapSkipsUnsupportedModel(t *testing.T) {
	body := []byte(`{"model":"claude-haiku-4-5","max_tokens":20,"messages":[{"role":"user","content":"Say OK."}]}`)
	if out, changed := applySmallRequestEffortCap(body, defaultSmallRequestEffortCapBytes); changed {
		t.Fatalf("haiku-4-5 不支持 effort，不应注入，实际改写为 %s", out)
	}
	supported := []byte(`{"model":"claude-opus-5-5","max_tokens":20,"messages":[{"role":"user","content":"Say OK."}]}`)
	out, changed := applySmallRequestEffortCap(supported, defaultSmallRequestEffortCapBytes)
	if !changed {
		t.Fatal("opus-5-5 支持 effort，应注入")
	}
	if got := gjson.GetBytes(out, "output_config.effort").String(); got != "low" {
		t.Fatalf("effort = %q, want low", got)
	}
}

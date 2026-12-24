package slotkernel

import (
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestMetrics_IncSetRender(t *testing.T) {
	m := NewMetrics("slotkernel_")

	// 未写入的序列读 0。
	require.Equal(t, float64(0), m.Value("slots", map[string]string{"state": "ready"}))

	// gauge：标签乱序传入，输出按键排序。
	m.Set("slots", map[string]string{"state": "ready", "zone": "b"}, 2)
	m.Set("slots", map[string]string{"zone": "b", "state": "busy"}, 1)
	// 指标名写成不带前缀的相对名 → 补 prefix；已带前缀的 → 不重复补。
	m.Inc("requests_total", map[string]string{"outcome": "success"})
	m.Inc("requests_total", map[string]string{"outcome": "success"})
	m.Inc("slotkernel_requests_total", map[string]string{"outcome": "success"})
	m.Inc("requests_total", map[string]string{"outcome": "slot_timeout"})
	m.Add("requests_total", map[string]string{"outcome": "error"}, 2.5)
	// 无标签指标。
	m.Inc("restarts_total", nil)
	m.Set("wire_drift_score", nil, 7)
	// 反例：名字只以前缀开头但不是整段前缀（prefix="slot" 时 "slotkernel_x" 要补成 slotslotkernel_x）；
	// 这里 prefix 是 "slotkernel_"，"slotkernel_slots" 整段命中前缀就不补。
	m.Inc("telemetry_blocked_total", map[string]string{"host": "h1", "path": "/api/eval/"})

	require.Equal(t, float64(2), m.Value("slots", map[string]string{"state": "ready", "zone": "b"}))
	require.Equal(t, float64(2), m.Value("slots", map[string]string{"zone": "b", "state": "ready"}))
	require.Equal(t, float64(3), m.Value("requests_total", map[string]string{"outcome": "success"}))
	require.Equal(t, float64(2.5), m.Value("requests_total", map[string]string{"outcome": "error"}))
	require.Equal(t, float64(1), m.Value("restarts_total", nil))
	require.Equal(t, float64(7), m.Value("wire_drift_score", map[string]string{}))
	require.Equal(t, float64(1), m.Value("telemetry_blocked_total", map[string]string{"path": "/api/eval/", "host": "h1"}))

	out := m.Render()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	require.Len(t, lines, 8)
	require.Contains(t, lines, `slotkernel_slots{state="ready",zone="b"} 2`)
	require.Contains(t, lines, `slotkernel_slots{state="busy",zone="b"} 1`)
	require.Contains(t, lines, `slotkernel_requests_total{outcome="success"} 3`)
	require.Contains(t, lines, `slotkernel_requests_total{outcome="error"} 2.5`)
	require.Contains(t, lines, `slotkernel_requests_total{outcome="slot_timeout"} 1`)
	require.Contains(t, lines, `slotkernel_restarts_total 1`)
	require.Contains(t, lines, `slotkernel_wire_drift_score 7`)
	require.Contains(t, lines, "slotkernel_telemetry_blocked_total{host=\"h1\",path=\"/api/eval/\"} 1")
	// 没有任何指标名被重复加前缀。
	require.NotContains(t, out, "slotkernel_slotkernel_")
	// 整体输出稳定排序。
	require.True(t, strings.HasPrefix(out, "slotkernel_requests_total{"))
	require.Equal(t, out, m.Render())

	// 自定义前缀：已带前缀不重复补，不带则补。
	custom := NewMetrics("custom_")
	custom.Inc("requests_total", nil)
	custom.Inc("custom_requests_total", nil)
	require.Equal(t, float64(2), custom.Value("requests_total", nil))
	require.Contains(t, custom.Render(), "custom_requests_total 2\n")
	require.NotContains(t, custom.Render(), "custom_custom_")

	// 空前缀回到默认 "slotkernel_"。
	def := NewMetrics("")
	def.Inc("requests_total", map[string]string{"outcome": "degraded"})
	require.Contains(t, def.Render(), `slotkernel_requests_total{outcome="degraded"} 1`+"\n")

	// 标签值转义。
	esc := NewMetrics("slotkernel_")
	esc.Inc("x_total", map[string]string{"path": "a\"b\\c\nd"})
	require.Contains(t, esc.Render(), `slotkernel_x_total{path="a\"b\\c\nd"} 1`+"\n")

	// 空注册表渲染为空串。
	require.Equal(t, "", NewMetrics("slotkernel_").Render())
	// nil 接收者不 panic。
	var nilM *Metrics
	nilM.Inc("any", nil)
	nilM.Set("any", nil, 1)
	require.Equal(t, float64(0), nilM.Value("any", nil))
	require.Equal(t, "", nilM.Render())
	require.NotEmpty(t, nilM.RenderAlertsYAML(3))
}

func TestMetrics_ConcurrentInc(t *testing.T) {
	m := NewMetrics("slotkernel_")
	const goroutines = 16
	const perGoroutine = 200
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perGoroutine; j++ {
				m.Inc("requests_total", map[string]string{"outcome": "success"})
				m.Set("wire_drift_score", nil, float64(j))
				_ = m.Render()
			}
		}()
	}
	wg.Wait()
	require.Equal(t, float64(goroutines*perGoroutine), m.Value("requests_total", map[string]string{"outcome": "success"}))
	require.Equal(t, float64(perGoroutine-1), m.Value("wire_drift_score", nil))
}

func TestDefaultAlertRules_SixRulesWithNames(t *testing.T) {
	rules := DefaultAlertRules("slotkernel_", 3)
	require.Len(t, rules, 6)

	wantNames := []string{
		"SlotKernelRestartsBurst",
		"SlotKernelWireDrift",
		"SlotKernelTelemetryBlockedBurst",
		"SlotKernelEgressFailureRate",
		"SlotKernelQueueTimeoutRate",
		"SlotKernelBillingNonStandard",
	}
	byName := make(map[string]AlertRule, len(rules))
	for i, r := range rules {
		require.Equal(t, wantNames[i], r.Name)
		byName[r.Name] = r
		require.NotEmpty(t, r.Expr)
		require.NotEmpty(t, r.For)
		require.NotEmpty(t, r.Severity)
	}

	restarts := byName["SlotKernelRestartsBurst"]
	require.Equal(t, "warning", restarts.Severity)
	require.Equal(t, "sum(increase(slotkernel_restarts_total[5m])) >= 3", restarts.Expr)

	drift := byName["SlotKernelWireDrift"]
	require.Equal(t, "slotkernel_wire_drift_score > 3", drift.Expr)

	blocked := byName["SlotKernelTelemetryBlockedBurst"]
	require.Equal(t, "sum(increase(slotkernel_telemetry_blocked_total[5m])) > 10", blocked.Expr)

	egress := byName["SlotKernelEgressFailureRate"]
	require.Equal(t, `slotkernel_egress_checks_total{outcome="failed"} / slotkernel_egress_checks_total > 0.2`, egress.Expr)

	queue := byName["SlotKernelQueueTimeoutRate"]
	require.Equal(t, `sum(increase(slotkernel_requests_total{outcome="slot_timeout"}[5m])) / sum(increase(slotkernel_requests_total[5m])) > 0.05`, queue.Expr)

	billing := byName["SlotKernelBillingNonStandard"]
	require.Equal(t, "warning", billing.Severity)
	require.Equal(t, "increase(slotkernel_billing_nonstandard_total[5m]) > 0", billing.Expr)

	// 阈值参数进入表达式；<=0 回退默认 3；前缀参数进入所有表达式。
	require.Equal(t, "slotkernel_wire_drift_score > 9", DefaultAlertRules("slotkernel_", 9)[1].Expr)
	require.Equal(t, "slotkernel_wire_drift_score > 3", DefaultAlertRules("slotkernel_", 0)[1].Expr)
	require.Equal(t, "slotkernel_wire_drift_score > 3", DefaultAlertRules("", -5)[1].Expr)
	custom := DefaultAlertRules("my_", 4)
	for _, r := range custom {
		require.Contains(t, r.Expr, "my_")
		require.NotContains(t, r.Expr, "slotkernel_")
	}
	require.Equal(t, "my_wire_drift_score > 4", custom[1].Expr)
}

func TestRenderAlertsYAML_ContainsRuleNamesAndParses(t *testing.T) {
	m := NewMetrics("slotkernel_")
	out := m.RenderAlertsYAML(6)
	require.NotEmpty(t, out)

	require.True(t, strings.HasPrefix(out, "groups:\n  - name: slotkernel\n    rules:\n"), "unexpected YAML shape:\n%s", out)
	for _, rule := range DefaultAlertRules("slotkernel_", 6) {
		require.Contains(t, out, "- alert: "+rule.Name)
		require.Contains(t, out, "expr: "+rule.Expr)
	}
	require.Contains(t, out, "severity: warning")
	require.Contains(t, out, "severity: critical")
	require.Contains(t, out, "slotkernel_wire_drift_score > 6")

	// 渲染结果可被 yaml.v3 解析回结构，字段映射到 Prometheus 规则的 alert/expr/for/labels.severity。
	var parsed struct {
		Groups []struct {
			Name  string `yaml:"name"`
			Rules []struct {
				Alert  string            `yaml:"alert"`
				Expr   string            `yaml:"expr"`
				For    string            `yaml:"for"`
				Labels map[string]string `yaml:"labels"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(out), &parsed))
	require.Len(t, parsed.Groups, 1)
	require.Equal(t, "slotkernel", parsed.Groups[0].Name)
	require.Len(t, parsed.Groups[0].Rules, 6)
	for i, r := range parsed.Groups[0].Rules {
		want := DefaultAlertRules("slotkernel_", 6)[i]
		require.Equal(t, want.Name, r.Alert)
		require.Equal(t, want.Expr, r.Expr)
		require.Equal(t, want.For, r.For)
		require.Equal(t, want.Severity, r.Labels["severity"])
	}

	// 自定义前缀的 Metrics 生成的规则表达式也跟随前缀。
	custom := NewMetrics("sfx_")
	customOut := custom.RenderAlertsYAML(5)
	require.Contains(t, customOut, "sfx_wire_drift_score > 5")
	require.NotContains(t, customOut, "slotkernel_")
	require.True(t, strings.HasPrefix(customOut, "groups:\n  - name: slotkernel\n    rules:\n"))
}

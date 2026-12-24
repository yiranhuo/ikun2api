package slotkernel

import (
	"bytes"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// defaultMetricPrefix 是 observability.metrics_prefix 的默认值。
const defaultMetricPrefix = "slotkernel_"

// Metrics 是一个极简的进程内 counter/gauge 注册表，可渲染为 Prometheus 文本暴露格式。
// 不依赖外部 prometheus 客户端库。并发安全。
//
// 序列键 = 完整指标名（已带前缀）+ 规范化后的标签串；计数器和仪表分开存放。
type Metrics struct {
	prefix   string
	mu       sync.Mutex
	counters map[string]float64
	gauges   map[string]float64
}

// NewMetrics 构造注册表。prefix 为空时取默认值 "slotkernel_"（observability.metrics_prefix）。
// 指标名在写入时若尚未以 prefix 开头，会自动补上；已带前缀的不重复补。
func NewMetrics(prefix string) *Metrics {
	return &Metrics{
		prefix:   normalizeMetricPrefix(prefix),
		counters: make(map[string]float64),
		gauges:   make(map[string]float64),
	}
}

func normalizeMetricPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return defaultMetricPrefix
	}
	return prefix
}

// Inc 给计数器 +1。
func (m *Metrics) Inc(name string, labels map[string]string) {
	m.Add(name, labels, 1)
}

// Add 给计数器累加 delta（可为负，用于测试/校正）。
func (m *Metrics) Add(name string, labels map[string]string, delta float64) {
	if m == nil {
		return
	}
	key := m.seriesKey(name, labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counters == nil {
		m.counters = make(map[string]float64)
	}
	m.counters[key] += delta
}

// Set 设置仪表值。
func (m *Metrics) Set(name string, labels map[string]string, v float64) {
	if m == nil {
		return
	}
	key := m.seriesKey(name, labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gauges == nil {
		m.gauges = make(map[string]float64)
	}
	m.gauges[key] = v
}

// Value 读取序列当前值：先查计数器，再查仪表，都没有返回 0。
func (m *Metrics) Value(name string, labels map[string]string) float64 {
	if m == nil {
		return 0
	}
	key := m.seriesKey(name, labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.counters[key]; ok {
		return v
	}
	if v, ok := m.gauges[key]; ok {
		return v
	}
	return 0
}

// Render 按 Prometheus 文本暴露格式输出所有序列，行形如：
//
//	<prefix><name>{k="v",...} <value>\n
//
// 标签按键排序，无标签时省略花括号（`<prefix><name> <value>\n`）；输出按序列名字典序稳定排序；
// 数值整数不带小数点，非整数用 %g。
func (m *Metrics) Render() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	merged := make(map[string]float64, len(m.counters)+len(m.gauges))
	for k, v := range m.gauges {
		merged[k] = v
	}
	for k, v := range m.counters {
		merged[k] = v
	}
	m.mu.Unlock()

	if len(merged) == 0 {
		return ""
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(' ')
		b.WriteString(formatMetricValue(merged[k]))
		b.WriteByte('\n')
	}
	return b.String()
}

// seriesKey 生成规范序列键：<fullName> 或 <fullName>{k="v",...}。
func (m *Metrics) seriesKey(name string, labels map[string]string) string {
	full := m.fullName(name)
	lbl := formatMetricLabels(labels)
	if lbl == "" {
		return full
	}
	return full + "{" + lbl + "}"
}

// fullName 清洗指标名并补前缀（已带前缀的不再重复补）。
func (m *Metrics) fullName(name string) string {
	name = sanitizeMetricName(strings.TrimSpace(name))
	prefix := ""
	if m != nil {
		prefix = m.prefix
	}
	if prefix == "" || strings.HasPrefix(name, prefix) {
		return name
	}
	return prefix + name
}

// sanitizeMetricName 把不在 [a-zA-Z0-9_:] 内的字符替换为 '_'；空名或首字符非法时
// 前置 '_'（首字符允许字母、'_'、':'）。
func sanitizeMetricName(name string) string {
	if name == "" {
		return "_"
	}
	var b strings.Builder
	b.Grow(len(name) + 1)
	for i, r := range name {
		valid := r == '_' || r == ':' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
		if valid {
			b.WriteRune(r)
		} else {
			if i == 0 && r >= '0' && r <= '9' {
				b.WriteByte('_')
			}
			b.WriteByte('_')
		}
	}
	return b.String()
}

// formatMetricLabels 按键排序并转义标签值（Prometheus 文本格式要求 \\、\"、\n 转义）。
func formatMetricLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(sanitizeMetricName(k))
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(labels[k]))
		b.WriteByte('"')
	}
	return b.String()
}

func escapeLabelValue(v string) string {
	if !strings.ContainsAny(v, "\\\"\n") {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 4)
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(v[i])
		}
	}
	return b.String()
}

// formatMetricValue 整数输出为整数字面量，其余按 %g。
func formatMetricValue(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	if v == math.Trunc(v) && math.Abs(v) < 1e15 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// ---- 告警规则（P2-09） ----

// AlertRule 是一条 Prometheus 兼容的告警规则。
type AlertRule struct {
	Name     string `yaml:"alert"`
	Expr     string `yaml:"expr"`
	For      string `yaml:"for,omitempty"`
	Severity string `yaml:"-"`
}

type alertRuleYAML struct {
	Alert  string            `yaml:"alert"`
	Expr   string            `yaml:"expr"`
	For    string            `yaml:"for,omitempty"`
	Labels map[string]string `yaml:"labels,omitempty"`
}

// MarshalYAML 把 Severity 渲染为 Prometheus 规则惯用的 labels.severity。
func (r AlertRule) MarshalYAML() (interface{}, error) {
	out := alertRuleYAML{Alert: r.Name, Expr: r.Expr, For: r.For}
	if r.Severity != "" {
		out.Labels = map[string]string{"severity": r.Severity}
	}
	return out, nil
}

type alertRuleGroup struct {
	Name  string      `yaml:"name"`
	Rules []AlertRule `yaml:"rules"`
}

type alertRulesFile struct {
	Groups []alertRuleGroup `yaml:"groups"`
}

// DefaultAlertRules 返回 6 条槽内核告警规则（表达式中的指标名使用 prefix）。
// prefix 为空时用 "slotkernel_"；driftThreshold<=0 时按默认阈值 3。
func DefaultAlertRules(prefix string, driftThreshold int) []AlertRule {
	prefix = normalizeMetricPrefix(prefix)
	if driftThreshold <= 0 {
		driftThreshold = defaultDriftThreshold
	}
	return []AlertRule{
		{
			Name:     "SlotKernelRestartsBurst",
			Expr:     fmt.Sprintf("sum(increase(%srestarts_total[5m])) >= 3", prefix),
			For:      "1m",
			Severity: "warning",
		},
		{
			Name:     "SlotKernelWireDrift",
			Expr:     fmt.Sprintf("%swire_drift_score > %d", prefix, driftThreshold),
			For:      "5m",
			Severity: "warning",
		},
		{
			Name:     "SlotKernelTelemetryBlockedBurst",
			Expr:     fmt.Sprintf("sum(increase(%stelemetry_blocked_total[5m])) > 10", prefix),
			For:      "5m",
			Severity: "warning",
		},
		{
			Name:     "SlotKernelEgressFailureRate",
			Expr:     fmt.Sprintf(`%segress_checks_total{outcome="failed"} / %segress_checks_total > 0.2`, prefix, prefix),
			For:      "5m",
			Severity: "critical",
		},
		{
			Name:     "SlotKernelQueueTimeoutRate",
			Expr:     fmt.Sprintf(`sum(increase(%srequests_total{outcome="slot_timeout"}[5m])) / sum(increase(%srequests_total[5m])) > 0.05`, prefix, prefix),
			For:      "5m",
			Severity: "warning",
		},
		{
			// 响应侧计费漂移（防封）：上游返回非 standard 的 usage.service_tier 或
			// anthropic-ratelimit-unified-status 不在 allowed/allowed_warning。
			Name:     "SlotKernelBillingNonStandard",
			Expr:     fmt.Sprintf("increase(%sbilling_nonstandard_total[5m]) > 0", prefix),
			For:      "1m",
			Severity: "warning",
		},
	}
}

// RenderAlertsYAML 把 DefaultAlertRules 渲染成 Prometheus rule_files 可加载的 YAML：
//
//	groups:
//	  - name: slotkernel
//	    rules: ...
func (m *Metrics) RenderAlertsYAML(threshold int) string {
	prefix := defaultMetricPrefix
	if m != nil {
		prefix = normalizeMetricPrefix(m.prefix)
	}
	doc := alertRulesFile{
		Groups: []alertRuleGroup{
			{Name: "slotkernel", Rules: DefaultAlertRules(prefix, threshold)},
		},
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		// 结构固定，正常不会失败；失败时退回空串，不 panic。
		return ""
	}
	_ = enc.Close()
	return buf.String()
}

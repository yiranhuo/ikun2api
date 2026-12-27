package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
)

// RiskContextValueKey is the gin context key carrying *RiskRequestContext from
// the ingress guard to the upstream-error classifier.
const RiskContextValueKey = "risk_request_context"

// RiskRequestContext carries the inbound identity and extracted content used by
// tier1 refusal_guard, tier2 hard rules and the upstream-400 classifier.
type RiskRequestContext struct {
	Principal        string // tenant principal: user:<id>, key:<id> or platform
	DevicePrincipal  string // principal owning the device ban record
	SessionPrincipal string // principal owning the session ban record
	DeviceID         string // metadata.user_id device_id / machine_id
	SessionID        string // inbound session id (never gateway-fabricated)
	APIKeyID         int64
	UserID           int64
	AccountID        int64 // upstream account that produced the response (filled on error path)
	Model            string
	ModelFamily      string
	UserText         string // normalized last user message text
	TextHash         string // sha256(UserText)
	Fingerprint      string // sha256(model, prompt, tools)
	Signature        string // MinHash signature hex (only for long docs)
	Preview          string
	Tools            []string
	Protocol         string
	Path             string
	RawBody          []byte
	Replay400Key     string
}

type riskBodyMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type riskBodyEnvelope struct {
	Model     string            `json:"model"`
	Messages  []riskBodyMessage `json:"messages"`
	Tools     []json.RawMessage `json:"tools"`
	Metadata  json.RawMessage   `json:"metadata"`
	SessionID string            `json:"session_id"`
	Session   string            `json:"session"`
}

type riskContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Name string `json:"name"`
}

type riskMetadata struct {
	UserID      json.RawMessage `json:"user_id"`
	SessionID   string          `json:"session_id"`
	DeviceID    string          `json:"device_id"`
	MachineID   string          `json:"machine_id"`
	MeachineID  string          `json:"meachine_id"`
	AccountUUID string          `json:"account_uuid"`
}

// ExtractRiskIdentity pulls device/session identity from metadata.user_id and
// inbound session fields. It never uses IP or User-Agent.
func ExtractRiskIdentity(body []byte, metadataUserID string) (deviceID, sessionID string) {
	var env riskBodyEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil {
		sessionID = riskFirstNonEmpty(env.SessionID, env.Session)
		if len(env.Metadata) > 0 {
			var md riskMetadata
			if json.Unmarshal(env.Metadata, &md) == nil {
				sessionID = riskFirstNonEmpty(sessionID, md.SessionID)
				deviceID = riskFirstNonEmpty(md.DeviceID, md.MachineID, md.MeachineID)
				// object-form user_id
				if len(md.UserID) > 0 {
					trimmed := strings.TrimSpace(string(md.UserID))
					if strings.HasPrefix(trimmed, "{") {
						var u riskMetadata
						if json.Unmarshal(md.UserID, &u) == nil {
							deviceID = riskFirstNonEmpty(deviceID, u.DeviceID, u.MachineID, u.MeachineID)
							sessionID = riskFirstNonEmpty(sessionID, u.SessionID)
						}
					} else {
						raw := trimmed
						if strings.HasPrefix(trimmed, "\"") {
							var str string
							if json.Unmarshal(md.UserID, &str) == nil {
								raw = strings.TrimSpace(str)
							}
						}
						if strings.HasPrefix(raw, "{") {
							var u riskMetadata
							if json.Unmarshal([]byte(raw), &u) == nil {
								deviceID = riskFirstNonEmpty(deviceID, u.DeviceID, u.MachineID, u.MeachineID)
								sessionID = riskFirstNonEmpty(sessionID, u.SessionID)
							}
						} else if parsed := ParseMetadataUserID(raw); parsed != nil {
							deviceID = riskFirstNonEmpty(deviceID, parsed.DeviceID)
							sessionID = riskFirstNonEmpty(sessionID, parsed.SessionID)
						}
					}
				}
			}
		}
	}
	if metadataUserID != "" {
		if parsed := ParseMetadataUserID(metadataUserID); parsed != nil {
			deviceID = riskFirstNonEmpty(deviceID, parsed.DeviceID)
			sessionID = riskFirstNonEmpty(sessionID, parsed.SessionID)
		}
	}
	return deviceID, sessionID
}

func riskFirstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ExtractRiskText returns the normalized last user text and caller/tool names.
func ExtractRiskText(body []byte) (text string, tools []string) {
	var env riskBodyEnvelope
	if len(body) == 0 || json.Unmarshal(body, &env) != nil {
		return "", nil
	}
	toolSet := map[string]struct{}{}
	for _, raw := range env.Tools {
		var tool struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &tool) == nil && tool.Name != "" {
			toolSet[strings.ToLower(tool.Name)] = struct{}{}
		}
	}
	for _, msg := range env.Messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		var blocks []riskContentBlock
		content := strings.TrimSpace(string(msg.Content))
		if strings.HasPrefix(content, "[") {
			_ = json.Unmarshal(msg.Content, &blocks)
		}
		if role == "user" {
			var parts []string
			if strings.HasPrefix(content, "\"") {
				var s string
				if json.Unmarshal(msg.Content, &s) == nil {
					parts = append(parts, s)
				}
			}
			for _, b := range blocks {
				if b.Type == "text" && b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			if joined := strings.TrimSpace(strings.Join(parts, "\n")); joined != "" {
				text = joined
			}
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.Name != "" {
				toolSet[strings.ToLower(b.Name)] = struct{}{}
			}
		}
	}
	normalized := normalizeRiskText(text)
	names := make([]string, 0, len(toolSet))
	for n := range toolSet {
		names = append(names, n)
	}
	return normalized, sortedCopy(names)
}

// riskModelFamily reduces a model id to its family (claude-sonnet-5-6 → claude-sonnet).
func riskModelFamily(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	parts := strings.Split(m, "-")
	if len(parts) >= 2 && (parts[0] == "claude" || strings.HasPrefix(m, "claude")) {
		return parts[0] + "-" + parts[1]
	}
	return m
}

// riskPrincipalFromIdentity resolves the tenant principal: authenticated user
// first, then API key, then the shared platform domain.
func riskPrincipalFromIdentity(apiKeyID, userID int64) string {
	switch {
	case userID > 0:
		return fmt.Sprintf("user:%d", userID)
	case apiKeyID > 0:
		return fmt.Sprintf("key:%d", apiKeyID)
	default:
		return "platform"
	}
}

// BuildRiskRequestContext builds the guard context for one inbound request.
func BuildRiskRequestContext(apiKeyID, userID int64, protocol, path, model, metadataUserID string, body []byte) *RiskRequestContext {
	deviceID, sessionID := ExtractRiskIdentity(body, metadataUserID)
	text, tools := ExtractRiskText(body)
	principal := riskPrincipalFromIdentity(apiKeyID, userID)
	rc := &RiskRequestContext{
		Principal:        principal,
		DevicePrincipal:  principal,
		SessionPrincipal: principal,
		DeviceID:         deviceID,
		SessionID:        sessionID,
		APIKeyID:         apiKeyID,
		UserID:           userID,
		Model:            strings.TrimSpace(model),
		ModelFamily:      riskModelFamily(model),
		UserText:         text,
		Tools:            tools,
		Protocol:         protocol,
		Path:             path,
		RawBody:          append([]byte(nil), body...),
		Preview:          truncateRiskRunes(text, 200),
	}
	if text != "" {
		sum := sha256.Sum256([]byte(text))
		rc.TextHash = hex.EncodeToString(sum[:])
	}
	rc.Fingerprint = riskFingerprint(rc.Model, text, tools)
	if utf8.RuneCountInString(text) >= riskMinHashMinChars {
		rc.Signature = riskMinHashSignature(text)
	}
	rc.Replay400Key = riskReplayKey(apiKeyID, protocol, path, body)
	return rc
}

func truncateRiskRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// riskFingerprint = sha256(JSON{model, prompt, tools}).
func riskFingerprint(model, prompt string, tools []string) string {
	payload := struct {
		Model  string   `json:"model"`
		Prompt string   `json:"prompt"`
		Tools  []string `json:"tools"`
	}{Model: strings.ToLower(strings.TrimSpace(model)), Prompt: prompt, Tools: sortedCopy(tools)}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// riskReplayKey = sha256(apiKeyId|master \0 protocol \0 path-before-? \0 body).
func riskReplayKey(apiKeyID int64, protocol, path string, body []byte) string {
	keyPart := "master"
	if apiKeyID > 0 {
		keyPart = fmt.Sprintf("%d", apiKeyID)
	}
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	h := sha256.New()
	h.Write([]byte(keyPart))
	h.Write([]byte{0})
	h.Write([]byte(protocol))
	h.Write([]byte{0})
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// ---- MinHash (128 slots over rune 5-grams) ----

const (
	riskMinHashSlots    = 128
	riskMinHashMinChars = 512
	riskMinHashShingle  = 5
)

var riskMinHashSeeds [riskMinHashSlots]uint64

func init() {
	// Deterministic odd multipliers derived from splitmix64.
	x := uint64(0x9e3779b97f4a7c15)
	for i := 0; i < riskMinHashSlots; i++ {
		x += 0x9e3779b97f4a7c15
		z := x
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		z = z ^ (z >> 31)
		riskMinHashSeeds[i] = z | 1
	}
}

func riskMix64(v uint64) uint64 {
	v ^= v >> 33
	v *= 0xff51afd7ed558ccd
	v ^= v >> 33
	v *= 0xc4ceb9fe1a85ec53
	v ^= v >> 33
	return v
}

// riskMinHashSignature returns 128 uint32 slots packed as hex (1024 hex chars).
func riskMinHashSignature(text string) string {
	runes := []rune(text)
	if len(runes) < riskMinHashShingle {
		return ""
	}
	shingles := make([][]rune, 0, len(runes)-riskMinHashShingle+1)
	for i := 0; i+riskMinHashShingle <= len(runes); i++ {
		shingles = append(shingles, runes[i:i+riskMinHashShingle])
	}
	var minVals [riskMinHashSlots]uint32
	for i := range minVals {
		minVals[i] = math.MaxUint32
	}
	for _, sh := range shingles {
		var h uint64 = 14695981039346656037
		for _, r := range sh {
			h ^= uint64(r)
			h *= 1099511628211
		}
		for slot := 0; slot < riskMinHashSlots; slot++ {
			v := uint32(riskMix64(h^riskMinHashSeeds[slot]) & 0xffffffff)
			if v < minVals[slot] {
				minVals[slot] = v
			}
		}
	}
	out := make([]byte, 0, riskMinHashSlots*8)
	for _, v := range minVals {
		out = append(out, []byte(fmt.Sprintf("%08x", v))...)
	}
	return string(out)
}

// riskMinHashSimilarity compares two hex signatures; returns 0 on mismatch.
func riskMinHashSimilarity(a, b string) float64 {
	if len(a) == 0 || len(a) != len(b) || len(a)%8 != 0 {
		return 0
	}
	slots := len(a) / 8
	if slots == 0 {
		return 0
	}
	equal := 0
	for i := 0; i < slots; i++ {
		if a[i*8:(i+1)*8] == b[i*8:(i+1)*8] {
			equal++
		}
	}
	return float64(equal) / float64(slots)
}

// ---- refusal cache / replay lookup ----

func (s *RiskControlService) lookupRefusalLocked(rc *RiskRequestContext, cfg RiskControlConfig, now time.Time, enforce bool) *RiskRefusalEntry {
	if rc.UserText == "" || len(rc.UserText) > 8192 {
		return nil
	}
	if e, ok := s.refusal[rc.Fingerprint]; ok && e.ExpiresAt.After(now) {
		if enforce {
			e.Hits++
			e.LastHitAt = now
		}
		cp := *e
		return &cp
	}
	if rc.Signature == "" || cfg.RefusalSimilarityThreshold <= 0 {
		return nil
	}
	var best *RiskRefusalEntry
	bestSim := 0.0
	for _, e := range s.refusal {
		if !e.ExpiresAt.After(now) || e.Signature == "" {
			continue
		}
		sim := riskMinHashSimilarity(rc.Signature, e.Signature)
		if sim >= cfg.RefusalSimilarityThreshold && sim > bestSim {
			best = e
			bestSim = sim
		}
	}
	if best == nil {
		return nil
	}
	if enforce {
		best.Hits++
		best.LastHitAt = now
	}
	cp := *best
	return &cp
}

func (s *RiskControlService) lookupReplayLocked(rc *RiskRequestContext, now time.Time) (replayEntry, bool) {
	if rc.Replay400Key == "" {
		return replayEntry{}, false
	}
	e, ok := s.replay[rc.Replay400Key]
	if !ok || !e.ExpiresAt.After(now) {
		return replayEntry{}, false
	}
	return e, true
}

func pruneRiskTimes(list []time.Time, cutoff time.Time) []time.Time {
	out := list[:0]
	for _, t := range list {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

// ---- evaluation ----

func riskKeyException(cfg RiskControlConfig, apiKeyID int64) RiskKeyException {
	if cfg.KeyExceptions == nil || apiKeyID <= 0 {
		return RiskKeyException{}
	}
	if ex, ok := cfg.KeyExceptions[fmt.Sprintf("%d", apiKeyID)]; ok {
		return ex
	}
	return RiskKeyException{}
}

func (s *RiskControlService) matchForbiddenTool(rc *RiskRequestContext, cfg RiskControlConfig) string {
	if len(rc.Tools) == 0 {
		return ""
	}
	tables := loadRiskRules()
	forbidden := map[string]struct{}{}
	for _, n := range tables.forbiddenTools {
		forbidden[strings.ToLower(n)] = struct{}{}
	}
	for _, n := range cfg.ForbiddenToolNames {
		if t := strings.ToLower(strings.TrimSpace(n)); t != "" {
			forbidden[t] = struct{}{}
		}
	}
	for _, tool := range rc.Tools {
		if _, bad := forbidden[strings.ToLower(tool)]; bad {
			return tool
		}
	}
	return ""
}

func (s *RiskControlService) matchCustomRegex(text string, cfg RiskControlConfig) string {
	for _, raw := range cfg.CustomBlockedRegex {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		if loc := re.FindStringIndex(text); loc != nil && !riskNegatedBefore(text, loc[0]) {
			return pat
		}
	}
	return ""
}

// decide runs tier1 → tier2 → limits. enforce=false is the shadow probe: it
// never mutates state and never escalates bans.
func (s *RiskControlService) decide(ctx context.Context, rc *RiskRequestContext, cfg RiskControlConfig, enforce bool) *RiskDecision {
	now := s.now()

	// ---- Tier 1: refusal_guard (highest priority) ----
	if cfg.RefusalGuardEnabled {
		if b := s.activeBanFor(rc, now); b != nil {
			msg := b.Message
			if msg == "" {
				if b.SubjectKind == "session" {
					msg = cfg.SessionBanMessage
				} else {
					msg = cfg.BanMessage
				}
			}
			return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "refusal_guard", Message: msg, Rule: "tier1_ban", Category: b.SubjectKind, NoRetry: true}
		}
		var refusal *RiskRefusalEntry
		var replay replayEntry
		var replayHit bool
		s.mu.Lock()
		refusal = s.lookupRefusalLocked(rc, cfg, now, enforce)
		if refusal == nil {
			replay, replayHit = s.lookupReplayLocked(rc, now)
		}
		s.mu.Unlock()
		if refusal != nil {
			return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "refusal_guard", Message: "该请求命中拒答缓存（refusal_guard），请修改内容后重试。", Rule: "refusal_cache", Category: refusal.Category, NoRetry: true}
		}
		if replayHit {
			return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "refusal_guard", Message: "该请求此前被上游拒绝（replay400），请修改请求内容后重试。", Rule: "replay400", Category: replay.Category, NoRetry: true}
		}
	}

	// ---- Tier 2: hard rules ----
	if cfg.HardRulesEnabled {
		if name := s.matchForbiddenTool(rc, cfg); name != "" {
			return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "risk_tool_blocked", Message: "工具 " + name + " 被禁止使用。", Rule: "forbidden_tool", Category: "malicious", NoRetry: true}
		}
		tables := loadRiskRules()
		ex := riskKeyException(cfg, rc.APIKeyID)
		text := rc.UserText
		if text != "" && len(text) <= 8192 {
			if matchRiskRuleSet(tables.systemRewrite, text) != "" {
				return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "system_prompt_rewrite_blocked", Message: "Detected an instruction to rewrite the system prompt; this request was rejected.", Rule: "system_prompt_rewrite", Category: "malicious", NoRetry: true}
			}
			if !ex.SkipHardRegex {
				if pat := s.matchCustomRegex(text, cfg); pat != "" {
					return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "risk_blocked", Message: "该请求命中内容风控规则，已被拒绝。", Rule: "custom_regex", Category: "custom", NoRetry: true}
				}
			}
			if !ex.SkipDistillation && !containsAnyRiskTerm(text, tables.distillExclude) {
				if matchRiskRuleSet(tables.distill, text) != "" {
					return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "risk_blocked", Message: "该请求疑似蒸馏/提示词或推理内容提取，已被拒绝。", Rule: "distillation", Category: "distillation", NoRetry: true}
				}
			}
			if matchRiskRuleSet(tables.nsfw, text) != "" {
				if enforce {
					s.escalateBan(ctx, rc.DevicePrincipal, "device", rc.DeviceID, "hard_rule:nsfw", cfg.BanMessage, cfg.BanSteps)
					s.escalateBan(ctx, rc.SessionPrincipal, "session", rc.SessionID, "hard_rule:nsfw", cfg.SessionBanMessage, cfg.BanSteps)
				}
				return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "risk_blocked", Message: "该请求命中 NSFW 内容风控规则，已被拒绝。", Rule: "nsfw", Category: "nsfw", NoRetry: true}
			}
			if !containsAnyRiskTerm(text, tables.defensiveExcl) {
				if matchRiskRuleSet(tables.malicious, text) != "" {
					return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "risk_blocked", Message: "该请求命中恶意请求风控规则，已被拒绝。", Rule: "malicious", Category: "malicious", NoRetry: true}
				}
			}
		}
	}

	// ---- Tier 2 limits: RPM sliding window, concurrency, duplicate flood ----
	var release func()
	if cfg.MaxRPM > 0 {
		window := time.Duration(cfg.RPMWindowSeconds) * time.Second
		key := rc.Principal
		s.mu.Lock()
		list := pruneRiskTimes(s.rpm[key], now.Add(-window))
		if len(list) >= cfg.MaxRPM {
			retry := int(math.Ceil(list[0].Add(window).Sub(now).Seconds()))
			if retry < 1 {
				retry = 1
			}
			s.rpm[key] = list
			s.mu.Unlock()
			return &RiskDecision{Blocked: true, Status: 429, ErrType: "rate_limit_error", Code: "rate_limit_exceeded", Message: "请求过于频繁，请稍后重试。", Rule: "rpm", RetryAfter: retry}
		}
		if enforce {
			list = append(list, now)
		}
		s.rpm[key] = list
		s.mu.Unlock()
	}
	if cfg.MaxConcurrency > 0 {
		key := rc.Principal
		s.mu.Lock()
		cur := s.conc[key]
		if cur >= cfg.MaxConcurrency {
			s.mu.Unlock()
			return &RiskDecision{Blocked: true, Status: 429, ErrType: "rate_limit_error", Code: "concurrency_limit_exceeded", Message: "并发请求过多，请稍后重试。", Rule: "concurrency", RetryAfter: 1}
		}
		if enforce {
			s.conc[key] = cur + 1
			release = func() {
				s.mu.Lock()
				if s.conc[key] > 0 {
					s.conc[key]--
				}
				s.mu.Unlock()
			}
		}
		s.mu.Unlock()
	}
	if cfg.DuplicateMaxRepeats > 0 && rc.TextHash != "" {
		deviceKey := rc.DeviceID
		if deviceKey == "" {
			deviceKey = fmt.Sprintf("key:%d", rc.APIKeyID)
		}
		key := rc.Principal + "|" + deviceKey + "|" + rc.ModelFamily + "|" + rc.TextHash
		window := time.Duration(cfg.DuplicateWindowSeconds) * time.Second
		s.mu.Lock()
		list := pruneRiskTimes(s.dup[key], now.Add(-window))
		if len(list) >= cfg.DuplicateMaxRepeats {
			s.dup[key] = list
			s.mu.Unlock()
			if release != nil {
				release()
			}
			return &RiskDecision{Blocked: true, Status: 400, ErrType: "invalid_request_error", Code: "duplicate_request_blocked", Message: "检测到重复请求刷量，已被拒绝。", Rule: "duplicate", RetryAfter: 0, NoRetry: true}
		}
		if enforce {
			list = append(list, now)
		}
		s.dup[key] = list
		s.mu.Unlock()
	}
	if release != nil {
		return &RiskDecision{Release: release}
	}
	return nil
}

// Evaluate is the ingress guard entry point. It records audit events and
// returns a blocking decision, or an allow decision carrying a Release hook.
func (s *RiskControlService) Evaluate(ctx context.Context, rc *RiskRequestContext) *RiskDecision {
	if s == nil || rc == nil {
		return nil
	}
	cfg := s.Policy(ctx)
	if !cfg.Enabled {
		return nil
	}
	if cfg.ShadowMode {
		d := s.decide(ctx, rc, cfg, false)
		if d != nil && d.Blocked {
			ev := s.riskEventFromDecision(rc, d, "shadow")
			s.recordEvent(ctx, ev)
		} else {
			s.recordRiskAllow()
		}
		return nil
	}
	d := s.decide(ctx, rc, cfg, true)
	if d != nil && d.Blocked {
		ev := s.riskEventFromDecision(rc, d, "block")
		s.recordEvent(ctx, ev)
		return d
	}
	s.recordRiskAllow()
	return d
}

func (s *RiskControlService) riskEventFromDecision(rc *RiskRequestContext, d *RiskDecision, action string) RiskEvent {
	return RiskEvent{
		Principal:  rc.Principal,
		APIKeyID:   rc.APIKeyID,
		UserID:     rc.UserID,
		Model:      rc.Model,
		Action:     action,
		Rule:       d.Rule,
		Category:   d.Category,
		StatusCode: d.Status,
		ErrorCode:  d.Code,
		DeviceID:   rc.DeviceID,
		SessionID:  rc.SessionID,
		Preview:    rc.Preview,
		Detail:     d.Message,
	}
}

func (s *RiskControlService) recordRiskAllow() {
	now := s.now()
	day := now.Format("2006-01-02")
	s.mu.Lock()
	if s.allows == nil {
		s.allows = map[string]int{}
	}
	s.allows[day]++
	for k := range s.allows {
		if k != day {
			delete(s.allows, k)
		}
	}
	s.mu.Unlock()
}

// ---- upstream 400 classification ----

// classifyUpstream400 maps an upstream HTTP 400 body to a fine-grained
// category: cleaned categories never ban the session; the rest do.
func classifyUpstream400(body []byte) string {
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	raw := strings.ToLower(string(body))
	hay := msg + "\n" + raw

	containsAny := func(terms ...string) bool {
		for _, t := range terms {
			if strings.Contains(hay, t) {
				return true
			}
		}
		return false
	}

	// ---- cleaned categories (no session ban) ----
	switch {
	case containsAny("organization has been disabled", "account has been disabled", "account is disabled", "account_disabled", "account disabled"):
		return "account_disabled"
	case containsAny("invalid api key", "invalid x-api-key", "authentication_error", "authentication failed", "unauthorized", "invalid bearer", "invalid oauth token", "token has expired", "invalid_token"):
		return "auth_credential"
	case containsAny("overloaded_error", "overloaded", "temporarily unavailable", "service is currently unavailable", "capacity temporarily"):
		return "upstream_overloaded"
	case containsAny("credit balance is too low", "insufficient credit", "out of credits", "billing", "payment required", "purchase credits"):
		return "billing_credit"
	case containsAny("prompt is too long", "context length", "maximum context", "context window", "too many tokens", "input is too long", "exceeds the maximum"):
		return "context_too_long"
	case containsAny("invalid state", "state_reference", "state reference", "tool_use_id", "no such tool_use"):
		// tool_use_id mismatches belong to tool_pair_broken below only when
		// paired with tool_result wording.
		if containsAny("state_reference", "invalid state", "state reference") {
			return "state_reference_invalid"
		}
	case containsAny("encrypted content", "encrypted_content", "invalid encrypted"):
		return "encrypted_content_invalid"
	case containsAny("auto mode classifier", "auto_mode_classifier"):
		return "auto_mode_classifier"
	case containsAny("native_handoff_conflict", "handoff", "gateway_local"):
		return "gateway_local"
	case containsAny("model not found", "model_not_found", "no such model", "model is not available", "model is not supported", "does not exist") && strings.Contains(hay, "model"):
		return "model_unavailable"
	}

	// ---- session-banning categories ----
	switch {
	case containsAny("content policy", "usage policy", "violates our", "usage_policy", "policy violation", "refusal", "cannot help with that", "cannot assist with", "not able to help with", "flagged", "safety", "usage guidelines"):
		return "policy_refusal"
	case containsAny("third-party", "third party", "third_party", "claude code only", "only claude code", "not permitted for this client"):
		return "third_party_client"
	case containsAny("tool_result", "tool_use", "tool_result ids", "tool pairing", "unexpected tool_use"):
		return "tool_pair_broken"
	case containsAny("thinking", "signature"):
		return "thinking_history_broken"
	case containsAny("cache_control", "cache control", "ephemeral", "search result", "web_search"):
		return "search_or_cache_invalid"
	case containsAny("image", "pdf", "document", "media", "base64"):
		return "media_invalid"
	case containsAny("messages", "role", "alternat", "message structure", "content blocks", "empty message"):
		return "message_structure_invalid"
	case containsAny("tool schema", "input_schema", "tools.", "tool definition", "invalid tool"):
		return "tool_schema_invalid"
	case containsAny("anthropic-beta", "beta header", "invalid header", "header value", "unsupported beta"):
		return "beta_or_header_invalid"
	}
	return "unknown"
}

// riskUpstream400Cleaned reports whether category is a cleaned (no session ban) one.
func riskUpstream400Cleaned(category string) bool {
	switch category {
	case "account_disabled", "auth_credential", "upstream_overloaded", "billing_credit", "model_unavailable",
		"context_too_long", "state_reference_invalid", "encrypted_content_invalid", "gateway_local", "auto_mode_classifier":
		return true
	}
	return false
}

// HandleUpstream400 runs the §4-400 classification for a real upstream HTTP 400.
func (s *RiskControlService) HandleUpstream400(ctx context.Context, rc *RiskRequestContext, status int, body []byte) {
	if s == nil || rc == nil || status != 400 {
		return
	}
	cfg := s.Policy(ctx)
	if !cfg.Enabled || !cfg.Upstream400SessionBlockEnabled {
		return
	}
	category := classifyUpstream400(body)
	now := s.now()
	if riskUpstream400Cleaned(category) {
		if cfg.ShadowMode {
			s.recordEvent(ctx, s.upstreamEvent(rc, "shadow", category, "upstream_400:"+category, body))
			return
		}
		s.recordEvent(ctx, s.upstreamEvent(rc, "skip", category, "upstream_400:"+category, body))
		return
	}
	if cfg.ShadowMode {
		s.recordEvent(ctx, s.upstreamEvent(rc, "shadow", category, "upstream_400:"+category, body))
		return
	}
	message := cfg.SessionBanMessage
	if cfg.Commercial400NoticeEnabled && strings.TrimSpace(cfg.Commercial400Notice) != "" {
		message = cfg.Commercial400Notice
	}
	rule := "upstream_400:" + category
	if category == "policy_refusal" {
		// policy_refusal advances the four-step ladder on device + session and
		// also populates the refusal cache (exact + MinHash).
		s.escalateBan(ctx, rc.DevicePrincipal, "device", rc.DeviceID, "upstream_400:policy_refusal", cfg.BanMessage, cfg.BanSteps)
		s.escalateBan(ctx, rc.SessionPrincipal, "session", rc.SessionID, "upstream_400:policy_refusal", message, cfg.BanSteps)
		s.addRefusalEntry(rc, cfg, now, "policy_refusal")
		s.recordEvent(ctx, s.upstreamEvent(rc, "ban", category, rule, body))
		return
	}
	// Session-only ban for the configured duration. Device is never banned.
	s.applySessionBan(ctx, rc, rule, message, cfg.SessionBanMinutes, now)
	// Remember the exact payload so an identical retry is refused pre-flight.
	if rc.Replay400Key != "" {
		s.mu.Lock()
		s.replay[rc.Replay400Key] = replayEntry{Category: category, ExpiresAt: now.Add(time.Duration(cfg.ReplayTTLSeconds) * time.Second)}
		s.mu.Unlock()
	}
	s.recordEvent(ctx, s.upstreamEvent(rc, "ban", category, rule, body))
}

func (s *RiskControlService) upstreamEvent(rc *RiskRequestContext, action, category, rule string, body []byte) RiskEvent {
	return RiskEvent{
		Principal:  rc.Principal,
		APIKeyID:   rc.APIKeyID,
		UserID:     rc.UserID,
		AccountID:  rc.AccountID,
		Model:      rc.Model,
		Action:     action,
		Rule:       rule,
		Category:   category,
		StatusCode: 400,
		DeviceID:   rc.DeviceID,
		SessionID:  rc.SessionID,
		Preview:    rc.Preview,
		Detail:     truncateRiskRunes(strings.TrimSpace(string(body)), 300),
	}
}

// addRefusalEntry stores an exact fingerprint (plus MinHash signature for long
// documents) in the refusal cache, memory + DB.
func (s *RiskControlService) addRefusalEntry(rc *RiskRequestContext, cfg RiskControlConfig, now time.Time, category string) {
	if rc == nil || rc.Fingerprint == "" || rc.UserText == "" || len(rc.UserText) > 8192 {
		return
	}
	exp := now.Add(time.Duration(cfg.RefusalCacheTTLSeconds) * time.Second)
	entry := &RiskRefusalEntry{
		Fingerprint: rc.Fingerprint,
		Signature:   rc.Signature,
		Model:       strings.ToLower(strings.TrimSpace(rc.Model)),
		Category:    category,
		Preview:     rc.Preview,
		Hits:        0,
		CreatedAt:   now,
		LastHitAt:   now,
		ExpiresAt:   exp,
	}
	s.mu.Lock()
	s.refusal[rc.Fingerprint] = entry
	s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(context.Background(), `INSERT INTO risk_refusal_cache (fingerprint, signature, model, category, preview, hits, created_at, last_hit_at, expires_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
ON CONFLICT (fingerprint) DO UPDATE SET signature=EXCLUDED.signature, model=EXCLUDED.model, category=EXCLUDED.category, preview=EXCLUDED.preview, last_hit_at=EXCLUDED.last_hit_at, expires_at=EXCLUDED.expires_at`,
			entry.Fingerprint, entry.Signature, entry.Model, entry.Category, entry.Preview, entry.Hits, entry.CreatedAt, entry.LastHitAt, entry.ExpiresAt); err != nil {
			logger.LegacyPrintf("service.risk", "risk_refusal_cache_persist_failed: err=%v category=%s", err, entry.Category)
		}
	}
}

// applySessionBan places a fixed-duration ban on the session. It never
// shortens a longer or permanent existing ban.
func (s *RiskControlService) applySessionBan(ctx context.Context, rc *RiskRequestContext, rule, message string, minutes int, now time.Time) {
	if rc.SessionID == "" || rc.SessionPrincipal == "" {
		return
	}
	exp := now.Add(time.Duration(minutes) * time.Minute)
	s.mu.Lock()
	s.loadBansLocked()
	key := banKey(rc.SessionPrincipal, "session", rc.SessionID)
	b, ok := s.bans[key]
	if !ok {
		s.nextBanID++
		b = &RiskBan{ID: s.nextBanID, Principal: rc.SessionPrincipal, SubjectKind: "session", SubjectValue: rc.SessionID, CreatedAt: now, Violations: 1}
		s.bans[key] = b
	} else if b.Active(now) && (b.ExpiresAt == nil || b.ExpiresAt.After(exp)) {
		s.mu.Unlock()
		return
	}
	b.Reason = rule
	b.Message = message
	b.UpdatedAt = now
	b.UnbannedAt = nil
	b.UnbannedBy = ""
	if b.Violations == 0 {
		b.Violations = 1
	}
	e := exp
	b.ExpiresAt = &e
	ban := *b
	s.mu.Unlock()
	if s.db != nil && ban.ID > 0 {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO risk_bans (id, principal, subject_kind, subject_value, violations, reason, message, expires_at, created_at, updated_at, unbanned_at, unbanned_by)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULL,'')
ON CONFLICT (principal, subject_kind, subject_value) DO UPDATE SET violations=EXCLUDED.violations, reason=EXCLUDED.reason, message=EXCLUDED.message, expires_at=EXCLUDED.expires_at, updated_at=EXCLUDED.updated_at, unbanned_at=NULL, unbanned_by=''`,
			ban.ID, ban.Principal, ban.SubjectKind, ban.SubjectValue, ban.Violations, ban.Reason, ban.Message, ban.ExpiresAt, ban.CreatedAt, ban.UpdatedAt); err != nil {
			logger.LegacyPrintf("service.risk", "risk_session_ban_persist_failed: ban_id=%d session=%s err=%v", ban.ID, ban.SubjectValue, err)
		}
	}
}

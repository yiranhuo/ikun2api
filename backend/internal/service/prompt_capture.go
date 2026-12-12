package service

// prompt_capture.go —— 「你是谁」探针请求落盘采集。
//
// 背景：部分 Claude Code 伪装渠道会在上游侧给请求补一段 ~4.5k token 的
// Claude Code 系统提示（计为 cache_creation_input_tokens），导致模型自称
// "我是 Claude Code"。用户看到的现象是：发出去的 body 只有 111 字节，
// 但 usage 里 input_tokens=2、cache_creation=4556。
//
// 为了在不改生产行为的前提下取证，这里在网关链路上做三件事：
//  1. 在请求正文（客户端原始 body）里模糊匹配「你是谁」/「who are you」，
//     命中则给本次请求打标，并在 gin.Context 上挂一个采集槽；
//  2. 转发时把真正发往上游的 wire body 记进槽，响应结束时把上游原始响应
//     （非流式为完整 body，流式为已转发的 SSE 帧）一并记进槽；
//  3. handler 记录 usage 之后调用 Finish，把一条 JSON 追加写入
//     $DATA_DIR/capture/capture.jsonl（默认 ./data/capture/capture.jsonl）。
//
// 设计约束：
//   - 只读旁路：任何采集失败都只记日志，绝不影响请求与计费；
//   - 有界内存：wire body / 响应各截断到 maxCaptureBodyBytes，流式帧总量另有上限；
//   - 开关默认开，可用 gateway.prompt_capture_enabled=false 关闭；
//   - 触发词表可用 gateway.prompt_capture_keywords 覆盖（逗号分隔）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/ip"
	"github.com/MACOS-DO/sub4api/internal/pkg/logger"
)

const (
	// promptCaptureContextKey 是 gin.Context 上的采集槽键。
	promptCaptureContextKey = "gateway.prompt_capture"
	// maxCaptureBodyBytes 是单段 body（wire body 或上游响应）的落盘上限。
	maxCaptureBodyBytes = 1 << 20 // 1 MiB
	// maxCaptureStreamBytes 是流式响应累积上限。
	maxCaptureStreamBytes = 256 << 10 // 256 KiB
	// defaultPromptCapturePath 是相对 DATA_DIR 的落盘路径。
	defaultPromptCapturePath = "capture/capture.jsonl"
)

// defaultPromptCaptureKeywords 是默认触发词。匹配是全模糊的：大小写不敏感、
// 忽略空白与标点，因此「你是谁？」「你是谁啊」「Who are you?」「whoareyou」
// 「你是誰」都会命中。
var defaultPromptCaptureKeywords = []string{"你是谁", "你是誰", "whoareyou"}

// promptCaptureTextPattern 在反斜杠转义被剥掉后的文本上做容忍性匹配：
// 允许词间插入空白、标点、问号、感叹号等任意非字母数字字符。
var (
	promptCaptureWhoAreYouRe = regexp.MustCompile(`(?i)who[\s\p{P}\p{Z}]*are[\s\p{P}\p{Z}]*you`)
	promptCaptureWhoYouZhRe  = regexp.MustCompile(`[你您][\s\p{P}\p{Z}]*[是是][\s\p{P}\p{Z}]*[谁誰]`)
)

// promptCaptureStripEscapes 把 JSON 转义序列还原成裸文本，便于正则跨转义匹配。
var promptCaptureUnicodeEscRe = regexp.MustCompile(`\\u([0-9a-fA-F]{4})`)

// promptCaptureDecodeUnicodeEscapes 把 \uXXXX 还原成字符（含中文），
// 避免 JSON 转义把「你是谁」拆成六个字节导致匹配失败。
func promptCaptureDecodeUnicodeEscapes(text string) string {
	if !strings.Contains(text, `\u`) {
		return text
	}
	return promptCaptureUnicodeEscRe.ReplaceAllStringFunc(text, func(m string) string {
		var code uint32
		for _, ch := range m[2:] {
			code <<= 4
			switch {
			case ch >= '0' && ch <= '9':
				code |= uint32(ch - '0')
			case ch >= 'a' && ch <= 'f':
				code |= uint32(ch-'a') + 10
			case ch >= 'A' && ch <= 'F':
				code |= uint32(ch-'A') + 10
			}
		}
		if code < 0x20 {
			return " "
		}
		return string(rune(code))
	})
}

var promptCaptureStripEscapes = strings.NewReplacer(
	`\u0020`, " ", `\n`, " ", `\t`, " ", `\r`, " ",
	`\"`, `"`, `\\`, `\`, `\/`, "/",
)

// PromptCapture 是一次命中请求的采集槽。字段在请求生命周期内由网关各环节
// 依次填充，最后由 handler 调用落盘。
type PromptCapture struct {
	mu sync.Mutex
	// store 指向判定时使用的 store（生产即进程单例），Finish 落盘用它，
	// 便于测试注入临时目录而不必改全局状态。
	store *PromptCaptureStore

	requestID string
	startedAt time.Time

	clientBodyBytes int
	wireBodyBytes   int
	wireBody        []byte
	wireTruncated   bool

	requestHeaders map[string]string

	upstreamStatus  int
	upstreamHeaders map[string]string
	upstreamBody    []byte
	upstreamTrunc   bool
	streamFrames    bytes.Buffer

	usage    *ClaudeUsage
	usageRow *UsageLog
	account  *Account
	apiKey   *APIKey

	matchedBy []string
	writeErr  error
	flushed   bool
	// deferred 非空表示计费路径已接手落盘，兜底 FlushIfPending 只等待。
	deferred *promptCaptureDeferred
}

// promptCaptureDeferredWait 是兜底等待计费落盘的上限，超时自行落盘避免卡请求。
const promptCaptureDeferredWait = 15 * time.Second

// PromptCaptureStore 负责判定与落盘。零值不可用，用 NewPromptCaptureStore。
type PromptCaptureStore struct {
	path string

	enabled atomic.Bool
	// customKeywords 非空时替换默认词表（仍需走正则，保证模糊匹配）。
	customKeywords []string

	writeMu sync.Mutex
}

var (
	promptCaptureStoreInstance *PromptCaptureStore
	promptCaptureStoreOnce     sync.Once
)

// PromptCaptureStoreDefault 返回进程级单例。首次调用时按 DATA_DIR 解析落盘路径。
func PromptCaptureStoreDefault() *PromptCaptureStore {
	promptCaptureStoreOnce.Do(func() {
		root := strings.TrimSpace(os.Getenv("DATA_DIR"))
		if root == "" {
			root = "./data"
		}
		store := &PromptCaptureStore{path: filepath.Join(root, filepath.FromSlash(defaultPromptCapturePath))}
		store.enabled.Store(true)
		promptCaptureStoreInstance = store
	})
	return promptCaptureStoreInstance
}

// SetEnabled 切换开关（配置热更新可用）。
func (s *PromptCaptureStore) SetEnabled(v bool) {
	if s == nil {
		return
	}
	s.enabled.Store(v)
}

// SetKeywords 覆盖触发词。传空表示回到默认词表。
func (s *PromptCaptureStore) SetKeywords(words []string) {
	if s == nil {
		return
	}
	cleaned := make([]string, 0, len(words))
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			cleaned = append(cleaned, w)
		}
	}
	s.customKeywords = cleaned
}

// Path 返回落盘文件路径，供管理接口展示。
func (s *PromptCaptureStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// MatchPrompt 判定一段请求正文是否命中触发词，返回命中的词（用于取证留痕）。
func (s *PromptCaptureStore) MatchPrompt(body []byte) []string {
	if s == nil || len(body) == 0 || !s.enabled.Load() {
		return nil
	}
	words := s.customKeywords
	if len(words) == 0 {
		words = defaultPromptCaptureKeywords
	}

	text := promptCaptureDecodeUnicodeEscapes(promptCaptureStripEscapes.Replace(string(body)))
	lowered := strings.ToLower(text)

	hits := make([]string, 0, 2)
	for _, w := range words {
		lw := strings.ToLower(w)
		switch lw {
		case "whoareyou", "who are you":
			if promptCaptureWhoAreYouRe.MatchString(text) {
				hits = append(hits, w)
			}
		case "你是谁", "你是誰":
			if promptCaptureWhoYouZhRe.MatchString(text) {
				hits = append(hits, w)
			}
		default:
			if strings.Contains(lowered, lw) {
				hits = append(hits, w)
			}
		}
	}
	return hits
}

// AttachPromptCapture 在命中触发词时把采集槽挂到 gin.Context 上，并返回它。
// 未命中或采集关闭时返回 nil（调用方需判空）。
func (s *PromptCaptureStore) AttachPromptCapture(c *gin.Context, clientBody []byte, requestID string) *PromptCapture {
	if s == nil || c == nil || !s.enabled.Load() {
		return nil
	}
	hits := s.MatchPrompt(clientBody)
	if len(hits) == 0 {
		return nil
	}
	capture := &PromptCapture{
		store:           s,
		requestID:       requestID,
		startedAt:       time.Now(),
		clientBodyBytes: len(clientBody),
		matchedBy:       hits,
	}
	capture.requestHeaders = promptCaptureHeaders(c.Request.Header, []string{
		"user-agent", "anthropic-version", "anthropic-beta", "x-app", "content-type",
		"x-request-id", "x-client-request-id", "x-stainless-lang", "x-stainless-package-version",
	})
	s.rememberAttached(c, clientBody, requestID, capture)
	return capture
}

// PromptCaptureFromContext 取出挂在 gin.Context 上的采集槽，没有则返回 nil。
func PromptCaptureFromContext(c *gin.Context) *PromptCapture {
	if c == nil {
		return nil
	}
	if v, ok := c.Get(promptCaptureContextKey); ok {
		if capture, ok := v.(*PromptCapture); ok {
			return capture
		}
	}
	return nil
}

// SetRequestID 回填最终计费 request_id（网关层拿不到，只有 usage 落库那层有）。
func (p *PromptCapture) SetRequestID(requestID string) {
	if p == nil || strings.TrimSpace(requestID) == "" {
		return
	}
	p.mu.Lock()
	p.requestID = strings.TrimSpace(requestID)
	p.mu.Unlock()
}

// RecordWireBody 记录真正发往上游的请求体（已完成模型映射/CCH 签名等重写）。
func (p *PromptCapture) RecordWireBody(wire []byte, account *Account) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wireBodyBytes = len(wire)
	if len(wire) > maxCaptureBodyBytes {
		p.wireBody = append([]byte(nil), wire[:maxCaptureBodyBytes]...)
		p.wireTruncated = true
	} else {
		p.wireBody = append([]byte(nil), wire...)
	}
	if account != nil {
		p.account = account
	}
}

// RecordUpstreamResponse 记录上游响应头/状态与原始 body（非流式）。
func (p *PromptCapture) RecordUpstreamResponse(status int, header map[string][]string, body []byte) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.upstreamStatus = status
	p.upstreamHeaders = promptCaptureHeaders(header, []string{
		"content-type", "x-request-id", "x-oneapi-request-id", "x-new-api-version",
		"x-served-by", "server", "x-ratelimit-limit-requests", "cache-control",
		"anthropic-ratelimit-input-tokens-limit",
	})
	if len(body) > maxCaptureBodyBytes {
		p.upstreamBody = append([]byte(nil), body[:maxCaptureBodyBytes]...)
		p.upstreamTrunc = true
	} else {
		p.upstreamBody = append([]byte(nil), body...)
	}
}

// RecordStreamFrame 记录一帧已转发的上游 SSE 数据（流式），总量有上限。
func (p *PromptCapture) RecordStreamFrame(frame []byte) {
	if p == nil || len(frame) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.streamFrames.Len() >= maxCaptureStreamBytes {
		return
	}
	remain := maxCaptureStreamBytes - p.streamFrames.Len()
	if len(frame) > remain {
		frame = frame[:remain]
		p.upstreamTrunc = true
	}
	p.streamFrames.Write(frame)
	if remain > len(frame) {
		p.streamFrames.WriteByte('\n')
	}
}

// RecordUsage 记录最终计费 usage 与落库行（在 RecordUsage 之后调用）。
func (p *PromptCapture) RecordUsage(usage *ClaudeUsage, row *UsageLog, apiKey *APIKey) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if usage != nil {
		copied := *usage
		p.usage = &copied
	}
	if row != nil {
		copied := *row
		p.usageRow = &copied
	}
	if apiKey != nil {
		p.apiKey = apiKey
	}
}

// applyPromptCaptureConfig 把 gateway.prompt_capture_* 配置套到单例上。
// 未配置（nil/空串）时保持默认：开启 + 默认词表。
func applyPromptCaptureConfig(cfg *config.Config) {
	store := PromptCaptureStoreDefault()
	if store == nil || cfg == nil {
		return
	}
	if cfg.Gateway.PromptCaptureEnabled != nil {
		store.SetEnabled(*cfg.Gateway.PromptCaptureEnabled)
	}
	keywords := strings.TrimSpace(cfg.Gateway.PromptCaptureKeywords)
	if keywords == "" {
		store.SetKeywords(nil)
		return
	}
	parts := strings.Split(keywords, ",")
	store.SetKeywords(parts)
}

// promptCaptureDeferred 表示「落盘已经排给计费路径了」：兜底 FlushIfPending
// 在此期间只等待，不抢先写一条 usage 为空的记录。
type promptCaptureDeferred struct {
	done chan struct{}
	once sync.Once
}

// Release 通知等待方计费侧已落盘（或已放弃）。
func (d *promptCaptureDeferred) Release() {
	if d == nil {
		return
	}
	d.once.Do(func() { close(d.done) })
}

// Defer 声明「usage 落盘时会接手这次采集」，返回句柄供计费侧 Release。
func (p *PromptCapture) Defer() *promptCaptureDeferred {
	if p == nil {
		return nil
	}
	d := &promptCaptureDeferred{done: make(chan struct{})}
	p.mu.Lock()
	p.deferred = d
	p.mu.Unlock()
	return d
}

// FlushIfPending 是兜底落盘：handler 的 defer 调用它，保证即使请求走的是
// failover 全失败、客户端中断、或非 Anthropic 分支（没走到 RecordUsage）这些
// 路径，采集槽也一定会落盘一次。已落盘则不再重复写。
func (p *PromptCapture) FlushIfPending() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.flushed {
		p.mu.Unlock()
		return
	}
	deferred := p.deferred
	p.mu.Unlock()
	if deferred != nil {
		// 计费路径已经接手这次落盘：等它写完（带 usage）再走，避免写空记录。
		select {
		case <-deferred.done:
		case <-time.After(promptCaptureDeferredWait):
			logger.LegacyPrintf("service.capture", "[PromptCapture] deferred flush timeout, falling back to local flush")
			p.Finish(context.Background())
		}
		return
	}
	p.Finish(context.Background())
}

// promptCaptureRecord 是落盘的单行 JSON 结构。字段命名与服务器上既有排查
// 习惯对齐（request_id / cache_creation / cache_read / usage）。
type promptCaptureRecord struct {
	CapturedAt           time.Time         `json:"captured_at"`
	RequestID            string            `json:"request_id"`
	UpstreamRequestID    string            `json:"upstream_request_id,omitempty"`
	OneapiRequestID      string            `json:"oneapi_request_id,omitempty"`
	NewAPI               string            `json:"x_new_api_version,omitempty"`
	ServedBy             string            `json:"x_served_by,omitempty"`
	MatchedBy            []string          `json:"matched_by"`
	UserID               int64             `json:"user_id,omitempty"`
	APIKeyID             int64             `json:"api_key_id,omitempty"`
	AccountID            int64             `json:"account_id,omitempty"`
	AccountName          string            `json:"account_name,omitempty"`
	Platform             string            `json:"platform,omitempty"`
	Model                string            `json:"model,omitempty"`
	UpstreamModel        string            `json:"upstream_model,omitempty"`
	Stream               bool              `json:"stream"`
	ClientIP             string            `json:"client_ip,omitempty"`
	RequestHeaders       map[string]string `json:"request_headers,omitempty"`
	ClientBodyBytes      int               `json:"client_body_bytes"`
	WireBodyBytes        int               `json:"wire_body_bytes"`
	WireBody             string            `json:"wire_body,omitempty"`
	WireBodyTruncated    bool              `json:"wire_body_truncated"`
	UpstreamStatus       int               `json:"upstream_status,omitempty"`
	UpstreamHeaders      map[string]string `json:"upstream_headers,omitempty"`
	UpstreamBody         string            `json:"upstream_body,omitempty"`
	UpstreamBodyTrunc    bool              `json:"upstream_body_truncated"`
	Usage                *captureUsageView `json:"usage,omitempty"`
	UsageLogID           int64             `json:"usage_log_id,omitempty"`
	UsageLogRow          json.RawMessage   `json:"usage_log_row,omitempty"`
	RequestBodyHashBytes int               `json:"wire_minus_client_bytes"`
	DurationMs           int64             `json:"duration_ms"`
}

type captureUsageView struct {
	InputTokens       int  `json:"input_tokens"`
	OutputTokens      int  `json:"output_tokens"`
	CacheCreation     int  `json:"cache_creation_input_tokens"`
	CacheRead         int  `json:"cache_read_input_tokens"`
	CacheCreation5m   int  `json:"cache_creation_5m_tokens,omitempty"`
	CacheCreation1h   int  `json:"cache_creation_1h_tokens,omitempty"`
	CacheCreationFlag bool `json:"cache_creation_positive"`
}

// Finish 把采集槽序列化为一行 JSON 并追加写入 capture.jsonl。
// 失败只记日志，不返回错误给调用方（旁路取证，绝不影响主链路）。
func (p *PromptCapture) Finish(ctx context.Context) {
	if p == nil {
		return
	}
	store := p.store
	if store == nil {
		store = PromptCaptureStoreDefault()
	}
	if store == nil {
		return
	}

	p.mu.Lock()
	if p.flushed {
		p.mu.Unlock()
		return
	}
	p.flushed = true
	rec := promptCaptureRecord{
		CapturedAt:        p.startedAt,
		RequestID:         p.requestID,
		MatchedBy:         p.matchedBy,
		RequestHeaders:    p.requestHeaders,
		ClientBodyBytes:   p.clientBodyBytes,
		WireBodyBytes:     p.wireBodyBytes,
		WireBody:          promptCaptureString(p.wireBody),
		WireBodyTruncated: p.wireTruncated,
		UpstreamStatus:    p.upstreamStatus,
		UpstreamHeaders:   p.upstreamHeaders,
		UpstreamBody:      promptCaptureString(p.upstreamBody),
		UpstreamBodyTrunc: p.upstreamTrunc,
		DurationMs:        time.Since(p.startedAt).Milliseconds(),
	}
	if p.streamFrames.Len() > 0 {
		rec.UpstreamBody = strings.TrimRight(p.streamFrames.String(), "\n")
	}
	if p.upstreamHeaders != nil {
		rec.UpstreamRequestID = p.upstreamHeaders["x-request-id"]
		rec.OneapiRequestID = p.upstreamHeaders["x-oneapi-request-id"]
		rec.NewAPI = p.upstreamHeaders["x-new-api-version"]
		rec.ServedBy = p.upstreamHeaders["x-served-by"]
	}
	if p.account != nil {
		rec.AccountID = p.account.ID
		rec.AccountName = p.account.Name
		rec.Platform = p.account.Platform
	}
	if p.apiKey != nil {
		rec.APIKeyID = p.apiKey.ID
		rec.UserID = p.apiKey.UserID
	}
	if p.usage != nil {
		rec.Usage = &captureUsageView{
			InputTokens:       p.usage.InputTokens,
			OutputTokens:      p.usage.OutputTokens,
			CacheCreation:     p.usage.CacheCreationInputTokens,
			CacheRead:         p.usage.CacheReadInputTokens,
			CacheCreation5m:   p.usage.CacheCreation5mTokens,
			CacheCreation1h:   p.usage.CacheCreation1hTokens,
			CacheCreationFlag: p.usage.CacheCreationInputTokens > 0 || p.usage.CacheCreation5mTokens > 0 || p.usage.CacheCreation1hTokens > 0,
		}
	}
	if p.usageRow != nil {
		rec.UsageLogID = p.usageRow.ID
		rec.UserID = p.usageRow.UserID
		rec.APIKeyID = p.usageRow.APIKeyID
		rec.AccountID = p.usageRow.AccountID
		rec.Model = p.usageRow.Model
		rec.Stream = p.usageRow.Stream
		if p.usageRow.UpstreamModel != nil {
			rec.UpstreamModel = *p.usageRow.UpstreamModel
		}
		if raw, err := json.Marshal(p.usageRow); err == nil {
			rec.UsageLogRow = raw
		}
		if p.requestID == "" {
			rec.RequestID = p.usageRow.RequestID
		}
	}
	rec.RequestBodyHashBytes = rec.WireBodyBytes - rec.ClientBodyBytes
	p.mu.Unlock()

	if store.Append(rec) != nil {
		p.mu.Lock()
		p.writeErr = errors.New("append capture")
		p.mu.Unlock()
	}
	_ = ctx
}

// Append 把一条记录以 JSONL 形式追加到落盘文件。
func (s *PromptCaptureStore) Append(rec promptCaptureRecord) error {
	if s == nil || s.path == "" {
		return errors.New("prompt capture path is empty")
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		logger.LegacyPrintf("service.capture", "[PromptCapture] mkdir %s: %v", filepath.Dir(s.path), err)
		return err
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		logger.LegacyPrintf("service.capture", "[PromptCapture] open %s: %v", s.path, err)
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(line); err != nil {
		logger.LegacyPrintf("service.capture", "[PromptCapture] write %s: %v", s.path, err)
		return err
	}
	return nil
}

// promptCaptureString 保证落盘字符串是合法 UTF-8，避免截断在多字节中间。
func promptCaptureString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

// promptCaptureHeaders 抽取白名单响应/请求头，值拼接为逗号分隔。
func promptCaptureHeaders(h map[string][]string, allow []string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]string, len(allow))
	for _, name := range allow {
		if values, ok := h[name]; ok && len(values) > 0 {
			out[name] = strings.Join(values, ",")
		}
		for k, values := range h {
			if strings.EqualFold(k, name) && len(values) > 0 {
				out[name] = strings.Join(values, ",")
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// promptCaptureCtxKey 是 context.Context 上的采集槽键。gin.Context 不适合跨
// goroutine / 跨 worker 池传递，因此真实载体是请求的 context.Context：
// handler 在转发前把槽塞进去，RecordUsage 与 defer 都能顺着 ctx 取回。
type promptCaptureCtxKeyType struct{}

var promptCaptureCtxKey = promptCaptureCtxKeyType{}

// WithPromptCapture 把采集槽挂到 context 上。
func WithPromptCapture(ctx context.Context, capture *PromptCapture) context.Context {
	if ctx == nil || capture == nil {
		return ctx
	}
	return context.WithValue(ctx, promptCaptureCtxKey, capture)
}

// PromptCaptureFromCtx 从 context 取采集槽，没有则返回 nil。
func PromptCaptureFromCtx(ctx context.Context) *PromptCapture {
	if ctx == nil {
		return nil
	}
	if v, ok := ctx.Value(promptCaptureCtxKey).(*PromptCapture); ok {
		return v
	}
	return nil
}

// AttachPromptCaptureToRequest 判定请求正文并在命中时把采集槽挂到 c.Request.Context()。
// 返回挂载后的槽（未命中为空），调用方一般不需要再持有它。
func (s *PromptCaptureStore) AttachPromptCaptureToRequest(c *gin.Context, clientBody []byte, requestID string) *PromptCapture {
	// 同一请求可能被挂多次（handler 与 service 各一次，含重试轮次）。命中过就复用
	// 同一个槽，避免同一请求落出两条 JSONL 记录。
	if existing := s.reuseAttached(c, clientBody); existing != nil {
		if c != nil && c.Request != nil {
			c.Request = c.Request.WithContext(WithPromptCapture(c.Request.Context(), existing))
		}
		return existing
	}
	capture := s.AttachPromptCapture(c, clientBody, requestID)
	if capture == nil || c == nil || c.Request == nil {
		return nil
	}
	c.Request = c.Request.WithContext(WithPromptCapture(c.Request.Context(), capture))
	return capture
}

// promptCaptureSeenKey 记「这个 gin.Context 已经挂过槽」，用于去重。
const promptCaptureSeenKey = "prompt_capture_seen"

// rememberAttached 记录已挂载的槽，供同请求的后续调用复用。
func (s *PromptCaptureStore) rememberAttached(c *gin.Context, clientBody []byte, requestID string, capture *PromptCapture) {
	if c == nil || capture == nil {
		return
	}
	c.Set(promptCaptureContextKey, capture)
	c.Set(promptCaptureSeenKey, &promptCaptureSeen{bodyLen: len(clientBody), requestID: requestID, capture: capture})
}

// reuseAttached 如果本请求已经挂过槽，返回原槽（不再新建、不再重复计数）。
func (s *PromptCaptureStore) reuseAttached(c *gin.Context, clientBody []byte) *PromptCapture {
	if s == nil || c == nil || !s.enabled.Load() {
		return nil
	}
	if v, ok := c.Get(promptCaptureSeenKey); ok {
		if seen, ok := v.(*promptCaptureSeen); ok && seen != nil && seen.capture != nil {
			return seen.capture
		}
	}
	return nil
}

type promptCaptureSeen struct {
	bodyLen   int
	requestID string
	capture   *PromptCapture
}

// PromptCaptureClientIP 取客户端 IP，供 handler 填字段。
func PromptCaptureClientIP(c *gin.Context) string {
	if c == nil {
		return ""
	}
	return ip.GetClientIP(c)
}

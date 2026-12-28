package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// OAuthBrowserService drives the host-side remote-browser daemon for the
// "embedded browser OAuth" admin flow. The host daemon (deploy/oauth-browser)
// owns Chromium / Xtigervnc / websockify processes; this service keeps the PKCE
// session mapping, exchanges the callback code as soon as the daemon reports
// it, stops the remote browser (which wipes its profile/cookies), and exposes
// a small state machine to the admin UI:
//
//	starting -> ready -> logged_in | needs_manual_code | failed
//
// A session whose egress probe is blocked by Cloudflare is stopped immediately;
// Start only reports BlockedByExit=true eagerly when a daemon still decides the
// curl probe verdict synchronously; current daemons launch the headed browser
// regardless and the verdict arrives asynchronously through Status (state
// blocked_by_exit) after the browser window itself has been watched.

const (
	defaultOAuthBrowserControlURL = "http://172.20.0.1:9444"
	defaultOAuthBrowserTokenFile  = "/app/data/oauth-browser-token"
	oauthBrowserFlowTTL           = 20 * time.Minute
	oauthBrowserStartTimeout      = 45 * time.Second
	oauthBrowserPollTimeout       = 10 * time.Second
)

// OAuthBrowserError is a typed, HTTP-mappable error for the admin handler.
type OAuthBrowserError struct {
	Status  int
	Code    string
	Message string
}

func (e *OAuthBrowserError) Error() string { return e.Message }

func oauthBrowserErr(status int, code, msg string) *OAuthBrowserError {
	return &OAuthBrowserError{Status: status, Code: code, Message: msg}
}

// OAuthBrowserStartInput is the admin request to start a remote browser login.
type OAuthBrowserStartInput struct {
	ProxyID  *int64 `json:"proxy_id"`
	ProxyURL string `json:"proxy_url"`
}

// OAuthBrowserStartResult is what POST /start returns. SessionID is the OAuth
// PKCE session id (passed to /admin/accounts/exchange-code), not the daemon's
// internal browser id.
type OAuthBrowserStartResult struct {
	SessionID     string         `json:"session_id"`
	NovncURL      string         `json:"novnc_url"`
	WSURL         string         `json:"ws_url"`
	Status        string         `json:"status"`
	State         string         `json:"state"`
	BlockedByExit bool           `json:"blocked_by_exit"`
	Hint          string         `json:"hint,omitempty"`
	Probe         map[string]any `json:"probe,omitempty"`
	PluginVersion string         `json:"plugin_version,omitempty"`
}

// OAuthBrowserStatusResult is what GET /status returns.
type OAuthBrowserStatusResult struct {
	State     string     `json:"state"`
	SessionID string     `json:"session_id,omitempty"`
	NovncURL  string     `json:"novnc_url,omitempty"`
	WSURL     string     `json:"ws_url,omitempty"`
	Error     string     `json:"error,omitempty"`
	TokenInfo *TokenInfo `json:"token_info,omitempty"`
	ProxyID   *int64     `json:"proxy_id,omitempty"`
	Hint      string     `json:"hint,omitempty"`
}

const oauthBrowserBlockedHint = "所选出口在远程浏览器里持续被 Cloudflare 挑战，请换一个出口代理重试，或改用「本机浏览器打开」并贴回 code#state"

type oauthBrowserFlow struct {
	mu        sync.Mutex
	browserID string
	pkceID    string
	proxyID   *int64
	ownerID   int64
	state     string // starting | ready | logged_in | needs_manual_code | blocked_by_exit | failed
	createdAt time.Time
	updatedAt time.Time
	novncURL  string
	wsURL     string
	token     *TokenInfo
	lastError string
	hint      string
	exchanged bool
}

// OAuthBrowserService is the controller for host remote-browser OAuth sessions.
type OAuthBrowserService struct {
	oauth     *OAuthService
	proxyRepo ProxyRepository
	baseURL   string
	tokenEnv  string
	tokenFile string
	client    *http.Client
	now       func() time.Time
	mu        sync.Mutex
	flows     map[string]*oauthBrowserFlow // keyed by PKCE session id
}

// NewOAuthBrowserService builds the controller from environment configuration.
func NewOAuthBrowserService(oauth *OAuthService, proxyRepo ProxyRepository) *OAuthBrowserService {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("OAUTH_BROWSER_CONTROL_URL")), "/")
	if base == "" {
		base = defaultOAuthBrowserControlURL
	}
	tokenFile := strings.TrimSpace(os.Getenv("OAUTH_BROWSER_TOKEN_FILE"))
	if tokenFile == "" {
		tokenFile = defaultOAuthBrowserTokenFile
	}
	return &OAuthBrowserService{
		oauth:     oauth,
		proxyRepo: proxyRepo,
		baseURL:   base,
		tokenEnv:  strings.TrimSpace(os.Getenv("OAUTH_BROWSER_TOKEN")),
		tokenFile: tokenFile,
		client:    &http.Client{Timeout: oauthBrowserStartTimeout},
		now:       time.Now,
		flows:     map[string]*oauthBrowserFlow{},
	}
}

func (s *OAuthBrowserService) controlToken() (string, error) {
	if s.tokenEnv != "" {
		return s.tokenEnv, nil
	}
	raw, err := os.ReadFile(s.tokenFile)
	if err != nil {
		return "", oauthBrowserErr(http.StatusServiceUnavailable, "daemon_token_missing", "远程浏览器守护进程令牌不可用，请检查 OAUTH_BROWSER_TOKEN_FILE")
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", oauthBrowserErr(http.StatusServiceUnavailable, "daemon_token_missing", "远程浏览器守护进程令牌为空")
	}
	return tok, nil
}

// doControl performs one authenticated JSON call against the host daemon.
func (s *OAuthBrowserService) doControl(ctx context.Context, method, path string, payload any, origin string, timeout time.Duration) (int, map[string]any, error) {
	tok, err := s.controlToken()
	if err != nil {
		return 0, nil, err
	}
	var body io.Reader
	if payload != nil {
		raw, merr := json.Marshal(payload)
		if merr != nil {
			return 0, nil, oauthBrowserErr(http.StatusBadRequest, "invalid_request", "无法编码请求")
		}
		body = bytes.NewReader(raw)
	}
	reqCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, method, s.baseURL+path, body)
	if err != nil {
		return 0, nil, oauthBrowserErr(http.StatusBadGateway, "daemon_request_failed", "无法构造远程浏览器请求")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if origin != "" {
		req.Header.Set("X-OAuth-Origin", origin)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, err
		}
		return 0, nil, oauthBrowserErr(http.StatusServiceUnavailable, "daemon_unavailable", "远程浏览器守护进程不可达，请确认主机 ikun-oauth-browser 服务在运行")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out, nil
}

func (s *OAuthBrowserService) pruneFlows() {
	cutoff := s.now().Add(-oauthBrowserFlowTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, f := range s.flows {
		f.mu.Lock()
		old := f.updatedAt.Before(cutoff)
		f.mu.Unlock()
		if old {
			delete(s.flows, id)
		}
	}
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}

// validateProxy resolves the proxy for the remote browser. proxy_id is required
// (it must be an active proxy row); proxy_url may override the dial address but
// must be credential-free — Chromium's --proxy-server cannot carry user:pass.
func (s *OAuthBrowserService) validateProxy(ctx context.Context, in OAuthBrowserStartInput) (*int64, string, error) {
	proxyID := in.ProxyID
	if proxyID == nil || *proxyID <= 0 {
		return nil, "", oauthBrowserErr(http.StatusBadRequest, "proxy_required", "请选择用于远程浏览器的代理（proxy_id）")
	}
	if s.proxyRepo == nil {
		return nil, "", oauthBrowserErr(http.StatusServiceUnavailable, "proxy_repo_unavailable", "代理仓库不可用")
	}
	proxy, err := s.proxyRepo.GetByID(ctx, *proxyID)
	if err != nil || proxy == nil {
		return nil, "", oauthBrowserErr(http.StatusBadRequest, "proxy_not_found", fmt.Sprintf("代理 %d 不存在", *proxyID))
	}
	if !proxy.IsActive() || proxy.IsExpired(s.now()) {
		return nil, "", oauthBrowserErr(http.StatusBadRequest, "proxy_unavailable", fmt.Sprintf("代理 %d 不可用或已过期", *proxyID))
	}
	proxyURL := strings.TrimSpace(in.ProxyURL)
	if proxyURL != "" {
		u, perr := url.Parse(proxyURL)
		if perr != nil || u.Host == "" || u.Scheme == "" {
			return nil, "", oauthBrowserErr(http.StatusBadRequest, "invalid_proxy_url", "proxy_url 不是合法的代理地址")
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, "", oauthBrowserErr(http.StatusBadRequest, "unsupported_proxy_scheme", "proxy_url 仅支持 http/https/socks5/socks5h")
		}
		if u.User != nil {
			return nil, "", oauthBrowserErr(http.StatusBadRequest, "proxy_auth_not_supported", "远程浏览器暂不支持带账号密码的代理，请改用无认证出口或本机浏览器流程")
		}
	} else {
		proxyURL = proxy.URL()
		if u, perr := url.Parse(proxyURL); perr == nil && u.User != nil {
			return nil, "", oauthBrowserErr(http.StatusBadRequest, "proxy_auth_not_supported", "远程浏览器暂不支持带账号密码的代理，请改用无认证出口或本机浏览器流程")
		}
	}
	if strings.TrimSpace(proxyURL) == "" {
		return nil, "", oauthBrowserErr(http.StatusBadRequest, "no_proxy", "未绑定代理，拒绝以服务器直连出口发起 OAuth")
	}
	id := *proxyID
	return &id, proxyURL, nil
}

// Start launches a remote browser pointed at a freshly generated Claude OAuth URL.
func (s *OAuthBrowserService) Start(ctx context.Context, ownerID int64, in OAuthBrowserStartInput, origin string) (*OAuthBrowserStartResult, error) {
	if s.oauth == nil {
		return nil, oauthBrowserErr(http.StatusServiceUnavailable, "oauth_unavailable", "OAuth 服务未初始化")
	}
	s.pruneFlows()
	proxyID, proxyURL, err := s.validateProxy(ctx, in)
	if err != nil {
		return nil, err
	}
	gen, err := s.oauth.GenerateAuthURL(ctx, proxyID)
	if err != nil || gen == nil || gen.AuthURL == "" {
		msg := "生成授权地址失败"
		if err != nil {
			msg = err.Error()
		}
		return nil, oauthBrowserErr(http.StatusBadRequest, "auth_url_failed", msg)
	}

	code, snap, err := s.doControl(ctx, http.MethodPost, "/sessions", map[string]any{
		"start_url": gen.AuthURL,
		"proxy_url": proxyURL,
		"proxy_id":  *proxyID,
	}, origin, oauthBrowserStartTimeout)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		msg := strField(snap, "error")
		if msg == "" {
			msg = fmt.Sprintf("远程浏览器启动失败（HTTP %d）", code)
		}
		switch msg {
		case "proxy_auth_not_supported":
			return nil, oauthBrowserErr(http.StatusBadRequest, msg, "远程浏览器暂不支持带账号密码的代理，请改用无认证出口或本机浏览器流程")
		case "unsupported_proxy_scheme", "start_url required":
			return nil, oauthBrowserErr(http.StatusBadRequest, "invalid_proxy_url", "proxy_url 不受支持")
		}
		if code == http.StatusBadRequest {
			return nil, oauthBrowserErr(http.StatusBadRequest, "browser_start_rejected", msg)
		}
		return nil, oauthBrowserErr(http.StatusBadGateway, "browser_start_failed", msg)
	}
	browserID := strField(snap, "session_id")
	if browserID == "" {
		return nil, oauthBrowserErr(http.StatusBadGateway, "browser_start_failed", "远程浏览器没有返回会话 ID")
	}
	if boolField(snap, "blocked_by_exit") {
		// The chosen exit is challenged by Cloudflare: stop the browser right away
		// so no half-authenticated session lingers, and tell the UI to fall back.
		_, _, _ = s.doControl(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(browserID), nil, origin, oauthBrowserPollTimeout)
		hint := strField(snap, "hint")
		if hint == "" {
			hint = "所选出口被 Cloudflare 挑战，请改用「本机浏览器打开」并贴回 code#state"
		}
		probe, _ := snap["probe"].(map[string]any)
		return &OAuthBrowserStartResult{
			Status:        "blocked_by_exit",
			State:         "blocked_by_exit",
			BlockedByExit: true,
			Hint:          hint,
			Probe:         probe,
		}, nil
	}

	flow := &oauthBrowserFlow{
		browserID: browserID,
		pkceID:    gen.SessionID,
		proxyID:   proxyID,
		ownerID:   ownerID,
		state:     "starting",
		createdAt: s.now(),
		updatedAt: s.now(),
		novncURL:  strField(snap, "novnc_url"),
		wsURL:     strField(snap, "ws_url"),
	}
	if ds := strField(snap, "status"); ds == "ready" || ds == "starting" {
		flow.state = ds
	}
	s.mu.Lock()
	s.flows[gen.SessionID] = flow
	s.mu.Unlock()
	return &OAuthBrowserStartResult{
		SessionID: gen.SessionID,
		NovncURL:  flow.novncURL,
		WSURL:     flow.wsURL,
		Status:    flow.state,
		State:     flow.state,
	}, nil
}

func (s *OAuthBrowserService) flowFor(sessionID string) (*oauthBrowserFlow, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, oauthBrowserErr(http.StatusBadRequest, "session_id_required", "缺少 session_id")
	}
	s.mu.Lock()
	flow := s.flows[sessionID]
	s.mu.Unlock()
	if flow == nil {
		return nil, oauthBrowserErr(http.StatusNotFound, "session_not_found", "远程浏览器会话不存在或已结束")
	}
	return flow, nil
}

// Status polls the daemon and advances the state machine. When the daemon has
// captured the OAuth callback code, this performs the token exchange exactly
// once and then stops the remote browser (kills chrome+VNC, deletes profile).
func (s *OAuthBrowserService) Status(ctx context.Context, sessionID, origin string) (*OAuthBrowserStatusResult, error) {
	flow, err := s.flowFor(sessionID)
	if err != nil {
		return nil, err
	}
	flow.mu.Lock()
	if flow.state == "logged_in" && flow.token != nil {
		out := &OAuthBrowserStatusResult{State: "logged_in", SessionID: sessionID, TokenInfo: flow.token, ProxyID: flow.proxyID}
		flow.mu.Unlock()
		return out, nil
	}
	if flow.state == "blocked_by_exit" {
		// The browser was already stopped when this verdict was recorded; keep
		// answering with the verdict instead of polling a session that is gone.
		flow.mu.Unlock()
		return &OAuthBrowserStatusResult{
			State:   "blocked_by_exit",
			Hint:    oauthBrowserBlockedHint,
			ProxyID: flow.proxyID,
		}, nil
	}
	exchanged := flow.exchanged
	flow.mu.Unlock()
	if exchanged {
		return &OAuthBrowserStatusResult{State: "failed", SessionID: sessionID, Error: "授权码已兑换但账号尚未创建，请重新发起远程浏览器授权"}, nil
	}

	code, snap, err := s.doControl(ctx, http.MethodGet, "/sessions/"+url.PathEscape(flow.browserID), nil, origin, oauthBrowserPollTimeout)
	if err != nil {
		return nil, err
	}
	if code == http.StatusNotFound {
		return &OAuthBrowserStatusResult{State: "failed", SessionID: sessionID, Error: "远程浏览器会话已结束（超时或已被停止）"}, nil
	}
	if code != http.StatusOK {
		return nil, oauthBrowserErr(http.StatusBadGateway, "browser_status_failed", fmt.Sprintf("查询远程浏览器状态失败（HTTP %d）", code))
	}

	ds := strField(snap, "status")
	result := &OAuthBrowserStatusResult{
		State:     "starting",
		SessionID: sessionID,
		NovncURL:  firstNonEmptyOAuthBrowser(strField(snap, "novnc_url"), flow.novncURL),
		WSURL:     firstNonEmptyOAuthBrowser(strField(snap, "ws_url"), flow.wsURL),
		ProxyID:   flow.proxyID,
	}
	flow.mu.Lock()
	flow.updatedAt = s.now()
	if result.NovncURL != "" {
		flow.novncURL = result.NovncURL
	}
	if result.WSURL != "" {
		flow.wsURL = result.WSURL
	}
	flow.mu.Unlock()

	switch ds {
	case "starting", "ready":
		result.State = ds
		return result, nil
	case "code_found":
		cbCode := strField(snap, "code")
		cbState := strField(snap, "oauth_state")
		if cbCode == "" {
			result.State = "failed"
			result.Error = "远程浏览器报告已拿到授权码，但内容为空"
			return result, nil
		}
		exchangeCode := cbCode
		if cbState != "" && !strings.Contains(cbCode, "#") {
			exchangeCode = cbCode + "#" + cbState
		}

		flow.mu.Lock()
		if flow.exchanged || flow.state == "logged_in" {
			tok := flow.token
			flow.mu.Unlock()
			if tok != nil {
				return &OAuthBrowserStatusResult{State: "logged_in", SessionID: sessionID, TokenInfo: tok, ProxyID: flow.proxyID}, nil
			}
			return &OAuthBrowserStatusResult{State: "failed", SessionID: sessionID, Error: "授权码兑换状态冲突，请重新发起授权"}, nil
		}
		flow.exchanged = true
		flow.mu.Unlock()

		token, exErr := s.oauth.ExchangeCode(ctx, &ExchangeCodeInput{SessionID: flow.pkceID, Code: exchangeCode, ProxyID: flow.proxyID})
		if exErr != nil {
			msg := exErr.Error()
			flow.mu.Lock()
			flow.state = "failed"
			flow.lastError = msg
			flow.mu.Unlock()
			_, _, _ = s.doControl(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(flow.browserID), nil, origin, oauthBrowserPollTimeout)
			result.State = "failed"
			result.Error = msg
			return result, nil
		}
		flow.mu.Lock()
		flow.token = token
		flow.state = "logged_in"
		flow.lastError = ""
		flow.mu.Unlock()
		// Logged in: clear cookies by killing chrome + VNC and deleting the profile.
		_, _, _ = s.doControl(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(flow.browserID), nil, origin, oauthBrowserPollTimeout)
		result.State = "logged_in"
		result.TokenInfo = token
		return result, nil
	case "blocked_by_exit":
		// The headed browser kept showing the Cloudflare challenge until the
		// daemon's CHALLENGE_TIMEOUT elapsed: stop the browser right away so no
		// half-authenticated session lingers, and tell the UI to fall back.
		_, _, _ = s.doControl(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(flow.browserID), nil, origin, oauthBrowserPollTimeout)
		flow.mu.Lock()
		flow.state = "blocked_by_exit"
		flow.lastError = "cloudflare_challenge"
		flow.mu.Unlock()
		result.State = "blocked_by_exit"
		result.Hint = oauthBrowserBlockedHint
		if msg := strField(snap, "error"); msg != "" && msg != "cloudflare_challenge" {
			result.Error = msg
		}
		return result, nil
	case "needs_manual":
		flow.mu.Lock()
		flow.state = "needs_manual_code"
		flow.mu.Unlock()
		result.State = "needs_manual_code"
		result.Hint = "未在 45 秒内自动捕获授权码：请在上方浏览器里完成登录，或把回调地址里的 code#state 贴到下方输入框手动完成授权。"
		return result, nil
	case "failed":
		msg := strField(snap, "error")
		if msg == "" {
			msg = "远程浏览器异常退出"
		}
		flow.mu.Lock()
		flow.state = "failed"
		flow.lastError = msg
		flow.mu.Unlock()
		result.State = "failed"
		result.Error = msg
		return result, nil
	default:
		result.State = ds
		return result, nil
	}
}

// Stop tears down the remote browser session (idempotent).
func (s *OAuthBrowserService) Stop(ctx context.Context, sessionID, origin string) (bool, error) {
	s.mu.Lock()
	flow := s.flows[sessionID]
	if sessionID != "" {
		if flow == nil {
			s.mu.Unlock()
			return false, nil
		}
		delete(s.flows, sessionID)
	}
	s.mu.Unlock()
	if flow == nil {
		return false, oauthBrowserErr(http.StatusBadRequest, "session_id_required", "缺少 session_id")
	}
	code, snap, err := s.doControl(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(flow.browserID), nil, origin, oauthBrowserPollTimeout)
	if err != nil {
		return false, err
	}
	if code == http.StatusOK || code == http.StatusNotFound {
		return boolField(snap, "stopped"), nil
	}
	return false, oauthBrowserErr(http.StatusBadGateway, "browser_stop_failed", fmt.Sprintf("停止远程浏览器失败（HTTP %d）", code))
}

// StopOwner drops every flow owned by the given admin (used when the owner logs out).
func (s *OAuthBrowserService) StopOwner(ctx context.Context, ownerID int64, origin string) {
	s.mu.Lock()
	ids := make([]string, 0)
	for id, f := range s.flows {
		if f.ownerID == ownerID {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		_, _ = s.Stop(ctx, id, origin)
	}
}

func firstNonEmptyOAuthBrowser(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// SetControlForTest overrides the daemon control endpoint and bearer token. Tests only.
func (s *OAuthBrowserService) SetControlForTest(baseURL, token string) {
	s.baseURL = strings.TrimRight(baseURL, "/")
	s.tokenEnv = token
	s.tokenFile = ""
}

// ControlURL reports the configured daemon control endpoint (tests/diagnostics).
func (s *OAuthBrowserService) ControlURL() string { return s.baseURL }

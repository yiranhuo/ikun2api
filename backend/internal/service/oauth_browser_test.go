//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/oauth"
	"github.com/stretchr/testify/require"
)

// fakeOAuthBrowserDaemon mimics deploy/oauth-browser/oauth_browser_daemon.py's
// control API for unit tests.
type fakeOAuthBrowserDaemon struct {
	mu            sync.Mutex
	srv           *httptest.Server
	token         string
	sessions      map[string]*fakeDaemonSession
	postCount     int
	deleteCount   int
	getCount      int
	blockNext     bool
	failLaunch    bool
	lastCreateReq map[string]any
	originSeen    string
	lastAuth      string
}

type fakeDaemonSession struct {
	id       string
	status   string
	code     string
	oauthSt  string
	novncURL string
	wsURL    string
	errMsg   string
}

func newFakeOAuthBrowserDaemon(t *testing.T) *fakeOAuthBrowserDaemon {
	t.Helper()
	d := &fakeOAuthBrowserDaemon{token: "test-daemon-token", sessions: map[string]*fakeDaemonSession{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/sessions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		d.mu.Lock()
		d.lastAuth = r.Header.Get("Authorization")
		d.originSeen = r.Header.Get("X-OAuth-Origin")
		d.postCount++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.lastCreateReq = body
		blocked := d.blockNext
		d.blockNext = false
		failLaunch := d.failLaunch
		d.mu.Unlock()
		if failLaunch {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "launch_failed: boom"})
			return
		}
		id := fmt.Sprintf("ob-%04d", d.postCount)
		novnc := d.srv.URL + "/oauth-browser-client/ob/tok" + id + "/vnc.html?autoconnect=1&resize=remote&path=websockify"
		ws := strings.Replace(d.srv.URL, "http://", "ws://", 1) + "/oauth-browser-client/ob/tok" + id + "/websockify"
		if blocked {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_id":      id,
				"status":          "starting",
				"blocked_by_exit": true,
				"hint":            "所选出口被 Cloudflare 挑战",
				"probe":           map[string]any{"blocked": true, "status": 403, "reason": "cloudflare_challenge"},
				"novnc_url":       novnc,
				"ws_url":          ws,
			})
			return
		}
		d.mu.Lock()
		d.sessions[id] = &fakeDaemonSession{id: id, status: "starting", novncURL: novnc, wsURL: ws}
		d.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"session_id": id, "status": "starting", "blocked_by_exit": false,
			"novnc_url": novnc, "ws_url": ws,
		})
	})
	mux.HandleFunc("/sessions/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/sessions/")
		d.mu.Lock()
		defer d.mu.Unlock()
		d.lastAuth = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodDelete:
			d.deleteCount++
			_, ok := d.sessions[id]
			delete(d.sessions, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"stopped": ok})
		case http.MethodGet:
			d.getCount++
			s, ok := d.sessions[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "session_not_found"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"session_id": s.id, "status": s.status, "code": s.code, "oauth_state": s.oauthSt,
				"novnc_url": s.novncURL, "ws_url": s.wsURL, "error": s.errMsg,
			})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	d.srv = httptest.NewServer(mux)
	t.Cleanup(d.srv.Close)
	return d
}

func (d *fakeOAuthBrowserDaemon) setStatus(id, status, code, state string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.sessions[id]; s != nil {
		s.status = status
		s.code = code
		s.oauthSt = state
	}
}

func newOAuthBrowserTestService(t *testing.T, client *mockClaudeOAuthClient) (*OAuthBrowserService, *fakeOAuthBrowserDaemon, *mockProxyRepoForOAuth) {
	t.Helper()
	d := newFakeOAuthBrowserDaemon(t)
	repo := &mockProxyRepoForOAuth{getByIDFunc: func(_ context.Context, id int64) (*Proxy, error) {
		if id == 7 {
			return &Proxy{ID: 7, Name: "us-exit", Protocol: "http", Host: "172.19.0.1", Port: 18091, Status: StatusActive}, nil
		}
		if id == 8 {
			return &Proxy{ID: 8, Name: "auth-exit", Protocol: "socks5", Host: "203.0.113.9", Port: 1080, Username: "u", Password: "p", Status: StatusActive}, nil
		}
		if id == 9 {
			return &Proxy{ID: 9, Name: "dead", Protocol: "http", Host: "203.0.113.10", Port: 8080, Status: "inactive"}, nil
		}
		return nil, fmt.Errorf("not found")
	}}
	oauthSvc := NewOAuthService(repo, client)
	svc := NewOAuthBrowserService(oauthSvc, repo)
	svc.baseURL = d.srv.URL
	svc.tokenEnv = d.token
	return svc, d, repo
}

func oauthBrowserInt64Ptr(v int64) *int64 { return &v }

func TestOAuthBrowser_StartRejectsWithoutProxyOrAdmin(t *testing.T) {
	svc, d, _ := newOAuthBrowserTestService(t, &mockClaudeOAuthClient{})
	_, err := svc.Start(context.Background(), 1, OAuthBrowserStartInput{}, "https://gw.example")
	require.Error(t, err)
	var obErr *OAuthBrowserError
	require.ErrorAs(t, err, &obErr)
	require.Equal(t, http.StatusBadRequest, obErr.Status)
	require.Equal(t, "proxy_required", obErr.Code)
	require.Equal(t, 0, d.postCount)

	_, err = svc.Start(context.Background(), 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(9)}, "https://gw.example")
	require.ErrorAs(t, err, &obErr)
	require.Equal(t, "proxy_unavailable", obErr.Code)

	_, err = svc.Start(context.Background(), 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7), ProxyURL: "ftp://172.19.0.1:18091"}, "https://gw.example")
	require.ErrorAs(t, err, &obErr)
	require.Equal(t, "unsupported_proxy_scheme", obErr.Code)
	require.Equal(t, 0, d.postCount)
}

func TestOAuthBrowser_StartBlockedByExit(t *testing.T) {
	svc, d, _ := newOAuthBrowserTestService(t, &mockClaudeOAuthClient{})
	d.blockNext = true
	res, err := svc.Start(context.Background(), 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	require.True(t, res.BlockedByExit)
	require.Equal(t, "blocked_by_exit", res.Status)
	require.Contains(t, res.Hint, "Cloudflare")
	require.Empty(t, res.SessionID)
	require.Equal(t, 1, d.postCount)
	require.Equal(t, 1, d.deleteCount, "blocked session must be stopped immediately")
	require.Equal(t, "Bearer test-daemon-token", d.lastAuth)
	require.Equal(t, "https://gw.example", d.originSeen)
	require.Equal(t, "http://172.19.0.1:18091", d.lastCreateReq["proxy_url"])
	require.Contains(t, d.lastCreateReq["start_url"], "/oauth/authorize")
}

// TestOAuthBrowser_StartAcceptsCredentialedProxy locks in that proxy rows with
// username/password (and proxy_url overrides carrying userinfo) are forwarded to
// the host daemon, which wraps them in a loopback authenticating bridge because
// Chromium's --proxy-server flag cannot carry credentials.
func TestOAuthBrowser_StartAcceptsCredentialedProxy(t *testing.T) {
	svc, d, _ := newOAuthBrowserTestService(t, &mockClaudeOAuthClient{})
	ctx := context.Background()

	// Proxy row 8 is a socks5 proxy with username/password.
	res, err := svc.Start(ctx, 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(8)}, "https://gw.example")
	require.NoError(t, err)
	require.NotEmpty(t, res.SessionID)
	require.False(t, res.BlockedByExit)
	require.Equal(t, "socks5://u:p@203.0.113.9:1080", d.lastCreateReq["proxy_url"])

	// An explicit proxy_url override carrying credentials is accepted verbatim.
	res2, err := svc.Start(ctx, 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7), ProxyURL: "http://user:p%40ss@172.19.0.1:18091"}, "https://gw.example")
	require.NoError(t, err)
	require.NotEmpty(t, res2.SessionID)
	require.Equal(t, "http://user:p%40ss@172.19.0.1:18091", d.lastCreateReq["proxy_url"])
}

func TestOAuthBrowser_StatusBlockedByExitAsync(t *testing.T) {
	svc, d, _ := newOAuthBrowserTestService(t, &mockClaudeOAuthClient{})
	ctx := context.Background()
	start, err := svc.Start(ctx, 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	require.False(t, start.BlockedByExit)
	d.mu.Lock()
	dsID := ""
	for id := range d.sessions {
		dsID = id
	}
	d.mu.Unlock()
	// The daemon now decides asynchronously: curl's 403 is informational only and the
	// headed browser is judged by what its window actually shows.
	d.setStatus(dsID, "blocked_by_exit", "", "")
	st, err := svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "blocked_by_exit", st.State)
	require.Contains(t, st.Hint, "Cloudflare")
	require.Equal(t, 1, d.deleteCount, "blocked browser must be stopped once reported")

	// Later polls keep answering the verdict without touching the stopped session.
	gets := d.getCount
	st2, err := svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "blocked_by_exit", st2.State)
	require.Equal(t, gets, d.getCount)

	stopped, err := svc.Stop(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.False(t, stopped)
}

func TestOAuthBrowser_FullLifecycleAutoExchange(t *testing.T) {
	var gotCode, gotVerifier, gotState, gotProxy string
	client := &mockClaudeOAuthClient{exchangeCodeFunc: func(ctx context.Context, code, codeVerifier, state, proxyURL string, isSetupToken bool) (*oauth.TokenResponse, error) {
		gotCode, gotVerifier, gotState, gotProxy = code, codeVerifier, state, proxyURL
		return &oauth.TokenResponse{AccessToken: "sk-ant-oat01-test", TokenType: "Bearer", ExpiresIn: 3600, RefreshToken: "rt-test", Scope: "user:inference", Organization: &oauth.OrgInfo{UUID: "org-uuid-1"}, Account: &oauth.AccountInfo{UUID: "acct-uuid-1", EmailAddress: "u@example.com"}}, nil
	}}
	svc, d, _ := newOAuthBrowserTestService(t, client)
	ctx := context.Background()

	start, err := svc.Start(ctx, 42, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	require.False(t, start.BlockedByExit)
	require.Equal(t, "starting", start.State)
	require.NotEmpty(t, start.SessionID)
	require.Contains(t, start.NovncURL, "/oauth-browser-client/ob/")
	require.Contains(t, start.WSURL, "/websockify")
	d.mu.Lock()
	dsID := ""
	for id := range d.sessions {
		dsID = id
	}
	d.mu.Unlock()

	st, err := svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "starting", st.State)

	d.setStatus(dsID, "ready", "", "")
	st, err = svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "ready", st.State)

	d.setStatus(dsID, "code_found", "authcode-123", "state-xyz")
	st, err = svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "logged_in", st.State)
	require.NotNil(t, st.TokenInfo)
	require.Equal(t, "sk-ant-oat01-test", st.TokenInfo.AccessToken)
	require.Equal(t, "authcode-123#state-xyz", gotCode)
	require.NotEmpty(t, gotVerifier)
	require.NotEmpty(t, gotState)
	require.Equal(t, "http://172.19.0.1:18091", gotProxy)
	require.True(t, d.deleteCount >= 1, "remote browser must be stopped after login")

	// Second poll returns cached token without re-exchanging or re-polling daemon.
	gets := d.getCount
	st2, err := svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "logged_in", st2.State)
	require.NotNil(t, st2.TokenInfo)
	require.Equal(t, gets, d.getCount)
}

func TestOAuthBrowser_NeedsManualCodeThenStop(t *testing.T) {
	svc, d, _ := newOAuthBrowserTestService(t, &mockClaudeOAuthClient{})
	ctx := context.Background()
	start, err := svc.Start(ctx, 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	d.mu.Lock()
	dsID := ""
	for id := range d.sessions {
		dsID = id
	}
	d.mu.Unlock()
	d.setStatus(dsID, "needs_manual", "", "")
	st, err := svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "needs_manual_code", st.State)
	require.NotEmpty(t, st.Hint)

	stopped, err := svc.Stop(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.True(t, stopped)
	// Stop is idempotent for unknown ids.
	stopped, err = svc.Stop(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.False(t, stopped)
	// Status after stop reports not found.
	_, err = svc.Status(ctx, start.SessionID, "https://gw.example")
	require.Error(t, err)
}

func TestOAuthBrowser_ExchangeFailureStopsBrowserAndKeepsFlow(t *testing.T) {
	client := &mockClaudeOAuthClient{exchangeCodeFunc: func(ctx context.Context, code, codeVerifier, state, proxyURL string, isSetupToken bool) (*oauth.TokenResponse, error) {
		return nil, fmt.Errorf("invalid_grant: code expired")
	}}
	svc, d, _ := newOAuthBrowserTestService(t, client)
	ctx := context.Background()
	start, err := svc.Start(ctx, 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	d.mu.Lock()
	dsID := ""
	for id := range d.sessions {
		dsID = id
	}
	d.mu.Unlock()
	d.setStatus(dsID, "code_found", "bad-code", "st")
	st, err := svc.Status(ctx, start.SessionID, "https://gw.example")
	require.NoError(t, err)
	require.Equal(t, "failed", st.State)
	require.Contains(t, st.Error, "invalid_grant")
	require.Equal(t, 1, d.deleteCount)
}

func TestOAuthBrowser_DaemonUnavailable(t *testing.T) {
	svc, d, _ := newOAuthBrowserTestService(t, &mockClaudeOAuthClient{})
	d.srv.Close()
	_, err := svc.Start(context.Background(), 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.Error(t, err)
	var obErr *OAuthBrowserError
	require.ErrorAs(t, err, &obErr)
	require.Equal(t, http.StatusServiceUnavailable, obErr.Status)
	require.Equal(t, "daemon_unavailable", obErr.Code)
}

func TestOAuthBrowser_ConcurrentSessionsIndependent(t *testing.T) {
	client := &mockClaudeOAuthClient{exchangeCodeFunc: func(ctx context.Context, code, codeVerifier, state, proxyURL string, isSetupToken bool) (*oauth.TokenResponse, error) {
		return &oauth.TokenResponse{AccessToken: "tok-" + code, TokenType: "Bearer", ExpiresIn: 3600, Scope: "user:inference"}, nil
	}}
	svc, d, _ := newOAuthBrowserTestService(t, client)
	ctx := context.Background()
	a, err := svc.Start(ctx, 1, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	b, err := svc.Start(ctx, 2, OAuthBrowserStartInput{ProxyID: oauthBrowserInt64Ptr(7)}, "https://gw.example")
	require.NoError(t, err)
	require.NotEqual(t, a.SessionID, b.SessionID)
	d.mu.Lock()
	ids := make([]string, 0)
	for id := range d.sessions {
		ids = append(ids, id)
	}
	d.mu.Unlock()
	require.Len(t, ids, 2)
	d.setStatus(ids[0], "code_found", "code0", "s0")
	d.setStatus(ids[1], "code_found", "code1", "s1")
	var wg sync.WaitGroup
	out := make([]*OAuthBrowserStatusResult, 2)
	errs := make([]error, 2)
	wg.Add(2)
	go func() { defer wg.Done(); out[0], errs[0] = svc.Status(ctx, a.SessionID, "https://gw.example") }()
	go func() { defer wg.Done(); out[1], errs[1] = svc.Status(ctx, b.SessionID, "https://gw.example") }()
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, "logged_in", out[0].State)
	require.Equal(t, "logged_in", out[1].State)
	require.True(t, strings.HasPrefix(out[0].TokenInfo.AccessToken, "tok-code"))
	require.True(t, strings.HasPrefix(out[1].TokenInfo.AccessToken, "tok-code"))
	// Each PKCE session exchanged its own code exactly once.
	require.NotEqual(t, out[0].TokenInfo.AccessToken, out[1].TokenInfo.AccessToken)
	_ = time.Second
}

package slotkernel

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testEffectiveConfig(requireProxy bool) *EffectiveSlotConfig {
	s := DefaultSlotKernelSettings()
	s.Egress.RequireBoundProxy = requireProxy
	return &EffectiveSlotConfig{SlotKernelSettings: *s, AccountID: 7, Source: "global"}
}

func TestEgress_NoProxyRefusedWhenRequired(t *testing.T) {
	b := NewEgressBinder(testEffectiveConfig(true))
	_, err := b.BindProxy(context.Background(), 7)
	require.ErrorIs(t, err, ErrNoBoundProxy)

	// resolver 返回空同样拒绝
	b.ProxyURLByAccount = func(int64) (string, error) { return "", nil }
	_, err = b.BindProxy(context.Background(), 7)
	require.ErrorIs(t, err, ErrNoBoundProxy)

	// resolver 有代理 → 放行
	b.ProxyURLByAccount = func(id int64) (string, error) {
		require.Equal(t, int64(7), id)
		return "http://127.0.0.1:18910", nil
	}
	u, err := b.BindProxy(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:18910", u)

	// require=false 时没有代理也放行（返回空）
	b2 := NewEgressBinder(testEffectiveConfig(false))
	u, err = b2.BindProxy(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, "", u)
}

// startFakeProxy 起一个最小 HTTP 代理：只对 CONNECT 回响应，responder 决定回什么。
func startFakeProxy(t *testing.T, responder func(conn net.Conn, target string)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				for {
					h, err := br.ReadString('\n')
					if err != nil || strings.TrimSpace(h) == "" {
						break
					}
				}
				fields := strings.Fields(line)
				target := ""
				if len(fields) >= 2 {
					target = fields[1]
				}
				responder(conn, target)
			}(c)
		}
	}()
	return "http://" + ln.Addr().String()
}

func TestEgress_DegradeAfter3Failures(t *testing.T) {
	proxyURL := startFakeProxy(t, func(conn net.Conn, target string) {
		_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
	})
	b := NewEgressBinder(testEffectiveConfig(true))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.True(t, b.Healthy())
	// 第 1、2 次：错误但不是 degraded
	for i := 1; i <= 2; i++ {
		err := b.CheckHealth(ctx, proxyURL)
		require.Error(t, err)
		require.False(t, errIsDegraded(err), "fail %d must not degrade yet", i)
		f, _, _ := b.HealthSnapshot()
		require.Equal(t, i, f)
	}
	// 第 3 次：degraded
	err := b.CheckHealth(ctx, proxyURL)
	require.True(t, errIsDegraded(err))
	require.False(t, b.Healthy())
}

func errIsDegraded(err error) bool {
	for err != nil {
		if err == ErrEgressUnhealthy {
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}

func TestEgress_HealthyProxyResetsFailureCount(t *testing.T) {
	fail := true
	proxyURL := startFakeProxy(t, func(conn net.Conn, target string) {
		if fail {
			_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
			return
		}
		require.Equal(t, "api.anthropic.com:443", target)
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	})
	b := NewEgressBinder(testEffectiveConfig(true))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.Error(t, b.CheckHealth(ctx, proxyURL))
	require.Error(t, b.CheckHealth(ctx, proxyURL))
	f, _, _ := b.HealthSnapshot()
	require.Equal(t, 2, f)
	fail = false
	require.NoError(t, b.CheckHealth(ctx, proxyURL))
	f, _, _ = b.HealthSnapshot()
	require.Equal(t, 0, f)
	require.True(t, b.Healthy())
}

func TestEgress_TCPRefusedCountsAsFailure(t *testing.T) {
	// 拿一个已关闭的端口
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	_ = ln.Close()
	b := NewEgressBinder(testEffectiveConfig(true))
	b.DialTimeout = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.Error(t, b.CheckHealth(ctx, "http://"+addr))
	f, _, _ := b.HealthSnapshot()
	require.Equal(t, 1, f)
	var _ = http.StatusOK
}

func TestParseProxyURL(t *testing.T) {
	p, err := parseProxyURL("http://user:pass@127.0.0.1:18910")
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", p.host)
	require.Equal(t, "18910", p.port)
	require.Equal(t, "user", p.user)
	require.Equal(t, "pass", p.pass)
	p, err = parseProxyURL("127.0.0.1:8080")
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", p.host)
	require.Equal(t, "8080", p.port)
	_, err = parseProxyURL("ftp://127.0.0.1:21")
	require.Error(t, err)
	_, err = parseProxyURL("")
	require.Error(t, err)
	_ = httptest.NewServer
}

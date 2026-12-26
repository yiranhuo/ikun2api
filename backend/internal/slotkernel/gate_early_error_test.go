package slotkernel

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newGateTestClient(t *testing.T, gate *TelemetryGate, accountID int64) *http.Client {
	t.Helper()
	caBytes, err := os.ReadFile(gate.CAPath())
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(caBytes))
	pu, err := url.Parse(TaggedProxyURL("http://"+gate.Addr(), accountID))
	require.NoError(t, err)
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu),
		TLSClientConfig: &tls.Config{RootCAs: pool, InsecureSkipVerify: true},
	}}
}

// G14: an upstream error response (status >= 400) must be reported to the
// response observer as soon as status + headers arrive, BEFORE the body has
// finished streaming. The in-flight native turn is then aborted without
// waiting for the full error body.
func TestTelemetryGate_EarlyErrorNotificationBeforeBodyRead(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.Header().Set("x-should-retry", "false")
		w.WriteHeader(http.StatusTooManyRequests)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow body"}}`))
	}))
	defer upstream.Close()
	released := false
	releaseBody := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer releaseBody()

	settings := DefaultSlotKernelSettings()
	gate := NewTelemetryGate(*settings)
	require.NotNil(t, gate)
	gate.dialAddr = strings.TrimPrefix(upstream.URL, "https://")
	_, err := gate.Start()
	require.NoError(t, err)
	defer gate.Close(t.Context())
	gate.tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	svc := newWireObservedSlotKernel(t, true, 1)
	gate.SetService(svc)

	early := make(chan int, 4)
	var earlyBody []byte
	var earlyHeader http.Header
	svc.SetUpstreamErrorObserver(func(accountID int64, statusCode int, header http.Header, body []byte) {
		if accountID != 77 {
			return
		}
		earlyHeader = header.Clone()
		earlyBody = append([]byte(nil), body...)
		early <- statusCode
	})
	full := make(chan string, 4)
	svc.SetResponseObserver(func(accountID int64, statusCode int, header http.Header, body []byte) {
		full <- string(body)
	})

	client := newGateTestClient(t, gate, 77)
	go func() {
		resp, rerr := client.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{"model":"m"}`))
		if rerr == nil {
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
	}()

	select {
	case status := <-early:
		require.Equal(t, http.StatusTooManyRequests, status)
		require.Equal(t, "1", earlyHeader.Get("Retry-After"))
		require.Equal(t, "false", earlyHeader.Get("x-should-retry"))
		require.Empty(t, earlyBody, "early notification fires before the body is read")
	case <-time.After(3 * time.Second):
		t.Fatal("upstream error observer was not called before the error body finished")
	}

	// The gate must still be waiting for the error body right now: the early
	// abort happened without it.
	select {
	case body := <-full:
		t.Fatalf("body observer fired before the body was released: %q", body)
	default:
	}
	releaseBody()

	// The full body still reaches body-level observers after it is read.
	select {
	case body := <-full:
		require.Contains(t, body, "slow body")
	case <-time.After(3 * time.Second):
		t.Fatal("full-body observer did not fire")
	}
}

// G14 negative control: a successful (200) /v1/messages response must not
// trigger the upstream-error observer.
func TestTelemetryGate_ErrorObserverNotCalledOnSuccess(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"message","content":[]}`))
	}))
	defer upstream.Close()

	gate := NewTelemetryGate(*DefaultSlotKernelSettings())
	require.NotNil(t, gate)
	gate.dialAddr = strings.TrimPrefix(upstream.URL, "https://")
	_, err := gate.Start()
	require.NoError(t, err)
	defer gate.Close(t.Context())
	gate.tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	svc := newWireObservedSlotKernel(t, true, 1)
	gate.SetService(svc)
	got := make(chan int, 1)
	svc.SetUpstreamErrorObserver(func(accountID int64, statusCode int, header http.Header, body []byte) {
		got <- statusCode
	})

	client := newGateTestClient(t, gate, 77)
	resp, err := client.Post("https://api.anthropic.com/v1/messages", "application/json", strings.NewReader(`{"model":"m"}`))
	require.NoError(t, err)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	select {
	case status := <-got:
		t.Fatalf("error observer called with %d on success", status)
	default:
	}
}

// TestInvalidateProxyTransports_ClearsCache：C2 — dropping cached transports
// yields a fresh transport instance for the same proxy URL.
func TestInvalidateProxyTransports_ClearsCache(t *testing.T) {
	gate := NewTelemetryGate(*DefaultSlotKernelSettings())
	require.NotNil(t, gate)
	tr1, err := gate.transportForProxy("http://127.0.0.1:18080")
	require.NoError(t, err)
	tr2, err := gate.transportForProxy("http://127.0.0.1:18080")
	require.NoError(t, err)
	require.Same(t, tr1, tr2)
	gate.InvalidateProxyTransports(1)
	tr3, err := gate.transportForProxy("http://127.0.0.1:18080")
	require.NoError(t, err)
	require.NotSame(t, tr1, tr3)
}

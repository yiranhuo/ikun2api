package cragkernel

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// UpstreamAbortError marks a turn cancelled because the upstream answered with
// an HTTP error (status >= 400) while the native CLI was still running. The
// gateway turns it into a failover error (G7) or, when the client connection
// was already committed, into an SSE error frame.
type UpstreamAbortError struct {
	AccountID  int64
	StatusCode int
	Header     http.Header
	Body       []byte
	Reason     string
}

func (e *UpstreamAbortError) Error() string {
	if e == nil {
		return "cragkernel: upstream abort"
	}
	if e.Reason != "" && e.StatusCode == 0 {
		return "cragkernel: turn aborted: " + e.Reason
	}
	return fmt.Sprintf("cragkernel: upstream returned %d; turn aborted (reason=%s)", e.StatusCode, e.Reason)
}

// Unwrap lets errors.Is(err, context.Canceled) hold for aborted turns.
func (e *UpstreamAbortError) Unwrap() error { return context.Canceled }

// flightTracker tracks in-flight turns per account so an upstream error (G14)
// or an account proxy change (C2) can cancel them immediately.
func (k *Kernel) initFlight() {
	k.flightMu.Lock()
	if k.flight == nil {
		k.flight = map[int64]map[uint64]context.CancelCauseFunc{}
	}
	k.flightMu.Unlock()
}

func (k *Kernel) registerFlight(accountID int64, sessionKey string, cancel context.CancelCauseFunc) func() {
	k.initFlight()
	k.flightMu.Lock()
	k.flightSeq++
	id := k.flightSeq
	m := k.flight[accountID]
	if m == nil {
		m = map[uint64]context.CancelCauseFunc{}
		k.flight[accountID] = m
	}
	m[id] = cancel
	k.flightMu.Unlock()
	return func() {
		k.flightMu.Lock()
		if mm := k.flight[accountID]; mm != nil {
			delete(mm, id)
			if len(mm) == 0 {
				delete(k.flight, accountID)
			}
		}
		k.flightMu.Unlock()
	}
}

// AbortTurn cancels every in-flight native turn of accountID with an
// *UpstreamAbortError carrying the upstream status, headers and body.
func (k *Kernel) AbortTurn(accountID int64, status int, header http.Header, body []byte) int {
	if k == nil || accountID <= 0 {
		return 0
	}
	var clone http.Header
	if header != nil {
		clone = header.Clone()
	}
	cp := append([]byte(nil), body...)
	cause := &UpstreamAbortError{AccountID: accountID, StatusCode: status, Header: clone, Body: cp, Reason: "upstream_error"}
	return k.cancelFlights(accountID, cause)
}

// AbortTurnsByAccount cancels every in-flight native turn of accountID with
// the given reason (e.g. proxy_changed / kernel_closed).
func (k *Kernel) AbortTurnsByAccount(accountID int64, reason string) int {
	if k == nil || accountID <= 0 {
		return 0
	}
	return k.cancelFlights(accountID, &UpstreamAbortError{AccountID: accountID, Reason: reason})
}

func (k *Kernel) cancelFlights(accountID int64, cause error) int {
	k.flightMu.Lock()
	m := k.flight[accountID]
	cancels := make([]context.CancelCauseFunc, 0, len(m))
	for _, c := range m {
		cancels = append(cancels, c)
	}
	k.flightMu.Unlock()
	for _, c := range cancels {
		c(cause)
	}
	return len(cancels)
}

// InFlightCount reports the number of registered turns for an account.
func (k *Kernel) InFlightCount(accountID int64) int {
	if k == nil {
		return 0
	}
	k.flightMu.Lock()
	defer k.flightMu.Unlock()
	return len(k.flight[accountID])
}

// Close cancels all in-flight turns, waits (bounded) for them to unwind and
// flushes the continuation ledger to disk. Safe to call more than once.
func (k *Kernel) Close() error {
	if k == nil {
		return nil
	}
	k.flightMu.Lock()
	k.closed = true
	accounts := make([]int64, 0, len(k.flight))
	for acc := range k.flight {
		accounts = append(accounts, acc)
	}
	k.flightMu.Unlock()
	for _, acc := range accounts {
		k.cancelFlights(acc, &UpstreamAbortError{AccountID: acc, Reason: "kernel_closed"})
	}
	done := make(chan struct{})
	go func() { k.turnWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	if k.ledger != nil {
		return k.ledger.Flush()
	}
	return nil
}

// Closed reports whether Close was called.
func (k *Kernel) Closed() bool {
	if k == nil {
		return true
	}
	k.flightMu.Lock()
	defer k.flightMu.Unlock()
	return k.closed
}

// turnContextError returns the cancel cause when present, else ctx.Err().
func turnContextError(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

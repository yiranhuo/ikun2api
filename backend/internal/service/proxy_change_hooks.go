package service

import "sync"

// AccountProxyChangeHook is notified after an account's bound proxy changed
// (C2): in-flight CRAG native turns for that account must be aborted and the
// telemetry gate's cached per-proxy transports dropped so the next turn dials
// the new exit immediately instead of reusing a pooled connection.
type AccountProxyChangeHook func(accountID int64, reason string)

var (
	accountProxyHookMu sync.RWMutex
	accountProxyHooks  []AccountProxyChangeHook
)

// RegisterAccountProxyChangeHook installs a process-wide hook. GatewayService
// registers its abortCragTurnsByAccount implementation from SetSlotKernel.
func RegisterAccountProxyChangeHook(fn AccountProxyChangeHook) {
	if fn == nil {
		return
	}
	accountProxyHookMu.Lock()
	accountProxyHooks = append(accountProxyHooks, fn)
	accountProxyHookMu.Unlock()
}

// resetAccountProxyChangeHooks clears installed hooks (tests only).
func resetAccountProxyChangeHooks() {
	accountProxyHookMu.Lock()
	accountProxyHooks = nil
	accountProxyHookMu.Unlock()
}

// notifyAccountProxyChanged fans out to every installed hook.
func notifyAccountProxyChanged(accountID int64, reason string) {
	if accountID <= 0 {
		return
	}
	accountProxyHookMu.RLock()
	hooks := append([]AccountProxyChangeHook(nil), accountProxyHooks...)
	accountProxyHookMu.RUnlock()
	for _, fn := range hooks {
		fn(accountID, reason)
	}
}

// proxyIDChanged reports whether an update from old to new actually switches
// the bound proxy (nil vs 0 both mean "no proxy").
func proxyIDChanged(oldID, newID *int64) bool {
	norm := func(p *int64) int64 {
		if p == nil || *p == 0 {
			return 0
		}
		return *p
	}
	return norm(oldID) != norm(newID)
}

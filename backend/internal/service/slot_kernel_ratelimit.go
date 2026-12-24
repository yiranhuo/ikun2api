package service

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// slotKernelWritebackTimeout bounds one asynchronous rate-limit writeback
// triggered by the slot telemetry gate.
const slotKernelWritebackTimeout = 10 * time.Second

// observeSlotKernelUpstreamResponse is the gateway-side account rate-limit
// writeback for native slot traffic (crag per-turn kernel + M1 resident slot).
// The telemetry gate observes every /v1/messages response the native Claude
// Code process receives and attributes it to the upstream account via the
// proxy userinfo marker; without this hook the native paths would consume the
// upstream 5h/7d windows and trigger 429/529 cooldowns without the scheduler
// ever learning about it.
//
// It mirrors the HTTP path: 2xx responses call UpdateSessionWindow (5h window
// + passive 5h/7d/7d_oi utilization sampling); >=400 responses call
// HandleUpstreamError (401 credential disable, 429 window exhaustion / temp
// unschedulable rules, 529 overload cooldown). Runs off the gate goroutine so
// DB writes never add latency to the proxied response.
func (s *GatewayService) observeSlotKernelUpstreamResponse(accountID int64, statusCode int, header http.Header, body []byte) {
	if s == nil || accountID <= 0 || s.rateLimitService == nil || s.accountRepo == nil {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("slot_kernel_ratelimit_writeback_panic", "account_id", accountID, "status", statusCode, "panic", r)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), slotKernelWritebackTimeout)
		defer cancel()
		account, err := s.accountRepo.GetByID(ctx, accountID)
		if err != nil || account == nil {
			return
		}
		if statusCode >= http.StatusBadRequest {
			model := ""
			if s.slotKernel != nil {
				model = s.slotKernel.LastObservedModel(accountID)
			}
			var shouldDisable bool
			if model != "" {
				shouldDisable = s.rateLimitService.HandleUpstreamError(ctx, account, statusCode, header, body, model)
			} else {
				shouldDisable = s.rateLimitService.HandleUpstreamError(ctx, account, statusCode, header, body)
			}
			if shouldDisable {
				slog.Warn("slot_kernel_native_account_disabled", "account_id", accountID, "status", statusCode)
			}
			return
		}
		s.rateLimitService.UpdateSessionWindow(ctx, account, header)
	}()
}

// slotKernelWritebackInstalled reports whether the gateway has an account
// repository and rate-limit service to write native observations back into.
func (s *GatewayService) slotKernelWritebackInstalled() bool {
	return s != nil && s.rateLimitService != nil && s.accountRepo != nil
}

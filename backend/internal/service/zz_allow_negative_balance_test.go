//go:build unit

package service

import (
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
)

// 默认配置（allow_negative_balance=false）必须保持原有语义：
// 余额 <= 0 一律判定为不满足资格；余额低于最小保留额同样不满足。
func TestBalanceBelowEligibilityThreshold_DefaultBlocksNonPositive(t *testing.T) {
	svc := &BillingCacheService{cfg: &config.Config{}}
	svc.cfg.Billing.MinimumBalanceReserve = 1.0

	cases := []struct {
		balance float64
		want    bool
	}{
		{-10, true},
		{-0.000001, true},
		{0, true},
		{0.5, true},
		{1.0, false},
		{100, false},
	}
	for _, c := range cases {
		if got := svc.balanceBelowEligibilityThreshold(c.balance); got != c.want {
			t.Fatalf("balance=%v want=%v got=%v", c.balance, c.want, got)
		}
	}
}

// allow_negative_balance=true 时余额为 0 或负数都必须放行。
// 但仍要保留 minimum_balance_reserve 对「正余额但过低」的保守下限。
func TestBalanceBelowEligibilityThreshold_AllowNegativePassesNonPositive(t *testing.T) {
	svc := &BillingCacheService{cfg: &config.Config{}}
	svc.cfg.Billing.AllowNegativeBalance = true
	svc.cfg.Billing.MinimumBalanceReserve = 1.0

	cases := []struct {
		balance float64
		want    bool
	}{
		{-1000, false},
		{-0.000001, false},
		{0, false},
		{0.5, true},
		{1.0, false},
	}
	for _, c := range cases {
		if got := svc.balanceBelowEligibilityThreshold(c.balance); got != c.want {
			t.Fatalf("balance=%v want=%v got=%v", c.balance, c.want, got)
		}
	}
}

// 没有 cfg 时不得 panic，且保持拒绝语义（fail-closed）。
func TestBalanceBelowEligibilityThreshold_NilConfig(t *testing.T) {
	svc := &BillingCacheService{}
	if !svc.balanceBelowEligibilityThreshold(0) {
		t.Fatal("nil config must keep blocking non-positive balance")
	}
	var nilSvc *BillingCacheService
	if !nilSvc.balanceBelowEligibilityThreshold(0) {
		t.Fatal("nil service must keep blocking non-positive balance")
	}
}

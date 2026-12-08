package config

import (
	"testing"

	"github.com/spf13/viper"
)

// 在途预留默认必须是关的。
//
// 它按 max_tokens 满额估算单请求费用（Claude Code 常见 32000/64000 →
// 单请求 8~9 美元），用户余额充足但并发较多时会凑出「假欠费」：
// 余额 220、19 个在途合计 215、第 20 个请求被判不足而 403。
// 关掉后只剩 balance <= 0 那道真欠费闸门，才是「有钱就不该 403」。
func TestInflightReservationDisabledByDefault(t *testing.T) {
	viper.Reset()
	defer viper.Reset()

	setDefaults()

	if viper.GetBool("billing.inflight_reservation.enabled") {
		t.Fatal("inflight reservation must default to disabled")
	}
}

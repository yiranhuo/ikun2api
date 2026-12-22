package slotkernel

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHealth_TransitionTable(t *testing.T) {
	s := NewSlot("slot-1", 42)
	require.Equal(t, SlotCold, s.StateOf())

	// 合法链：cold → starting → ready ↔ busy → degraded → starting（重启）→ ready → dead → starting
	for _, to := range []SlotState{SlotStarting, SlotReady, SlotBusy, SlotReady, SlotDegraded, SlotStarting, SlotReady, SlotDead, SlotStarting} {
		require.NoError(t, s.Transition(to), "-> %s", to)
		require.Equal(t, to, s.StateOf())
	}
	// 同状态幂等
	require.NoError(t, s.Transition(SlotStarting))
	require.Equal(t, SlotStarting, s.StateOf())

	// 非法迁移：cold 不能直达 ready/busy/dead
	cold := NewSlot("slot-2", 43)
	for _, to := range []SlotState{SlotReady, SlotBusy, SlotDegraded, SlotDead} {
		err := cold.Transition(to)
		require.Error(t, err, "cold -> %s must fail", to)
		var it *ErrInvalidTransition
		require.ErrorAs(t, err, &it)
		require.Equal(t, SlotCold, cold.StateOf())
	}
	// ready 不能回 starting（必须先 degraded/dead）
	require.NoError(t, s.Transition(SlotDead))
	require.NoError(t, s.Transition(SlotStarting))
	require.NoError(t, s.Transition(SlotReady))
	require.Error(t, s.Transition(SlotStarting))
	// dead 不能直达 busy
	require.NoError(t, s.Transition(SlotDead))
	require.Error(t, s.Transition(SlotBusy))
	// busy 不能直达 starting
	s2 := NewSlot("slot-3", 44)
	require.NoError(t, s2.Transition(SlotStarting))
	require.NoError(t, s2.Transition(SlotReady))
	require.NoError(t, s2.Transition(SlotBusy))
	require.Error(t, s2.Transition(SlotStarting))
}

func TestHealth_BackoffCapsAt5Per5Min(t *testing.T) {
	s := NewSlot("slot-1", 42)
	now := time.Unix(1_700_000_000, 0)

	// 前 5 次允许，第 6 次拒绝
	for i := 0; i < 5; i++ {
		require.True(t, s.MarkRestart(now.Add(time.Duration(i)*time.Second), 5), "restart #%d", i+1)
	}
	require.False(t, s.MarkRestart(now.Add(10*time.Second), 5), "6th restart within 5min must be refused")
	require.False(t, s.RestartAllowed(now.Add(10*time.Second), 5))

	// 窗口滑过 5 分钟后重新允许（第一次的时间点 + 5min 之后）
	require.True(t, s.RestartAllowed(now.Add(5*time.Minute+time.Second), 5))
	require.True(t, s.MarkRestart(now.Add(5*time.Minute+time.Second), 5))

	// max<=0 表示不限
	require.True(t, s.MarkRestart(now, 0))
	require.True(t, s.RestartAllowed(now, 0))
}

func TestRestartBackoffSequence(t *testing.T) {
	backoff := []int{1, 2, 4, 8, 16}
	want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 16 * time.Second, 16 * time.Second}
	for i, w := range want {
		require.Equal(t, w, RestartBackoff(backoff, i), "attempt %d", i)
	}
	require.Equal(t, time.Second, RestartBackoff(backoff, -1))
	require.Equal(t, time.Duration(0), RestartBackoff(nil, 0))
}

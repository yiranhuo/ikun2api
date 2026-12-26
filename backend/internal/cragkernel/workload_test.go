package cragkernel

import (
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/slotkernel"
)

func TestKernelWorkloadTracksAcquireAndFinish(t *testing.T) {
	k := NewKernel(nil, time.Minute)
	settings := slotkernel.DefaultSlotKernelSettings()
	settings.Capacity.MaxSlots = 4
	settings.Capacity.MaxSlotsPerAccount = 2

	rel1, err := k.acquireTurn(settings, 1001)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	rel2, err := k.acquireTurn(settings, 1002)
	if err != nil {
		t.Fatalf("acquire 2: %v", err)
	}
	snap := k.Workload()
	if snap.Active != 2 || snap.MaxTurns != 4 || snap.MaxTurnsPerAccount != 2 {
		t.Fatalf("unexpected workload header: %+v", snap)
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("accounts = %+v", snap.Accounts)
	}
	if snap.Accounts[0].AccountID != 1001 || snap.Accounts[0].ActiveTurns != 1 || snap.Accounts[0].TurnsStarted != 1 {
		t.Fatalf("account 1001 row = %+v", snap.Accounts[0])
	}

	k.turnFinished(1001, time.Now().Add(-50*time.Millisecond), "")
	k.turnFinished(1002, time.Now().Add(-10*time.Millisecond), "boom")
	rel1()
	rel2()

	snap = k.Workload()
	if snap.Active != 0 {
		t.Fatalf("active after release = %d", snap.Active)
	}
	byID := map[int64]WorkloadAccount{}
	for _, a := range snap.Accounts {
		byID[a.AccountID] = a
	}
	if a := byID[1001]; a.TurnsOK != 1 || a.TurnsFailed != 0 || a.LastError != "" || a.LastDurationMs <= 0 {
		t.Fatalf("account 1001 stats = %+v", a)
	}
	if a := byID[1002]; a.TurnsOK != 0 || a.TurnsFailed != 1 || a.LastError != "boom" {
		t.Fatalf("account 1002 stats = %+v", a)
	}
}

func TestKernelWorkloadPerAccountLimit(t *testing.T) {
	k := NewKernel(nil, time.Minute)
	settings := slotkernel.DefaultSlotKernelSettings()
	settings.Capacity.MaxSlots = 4
	settings.Capacity.MaxSlotsPerAccount = 1
	rel, err := k.acquireTurn(settings, 7)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, err := k.acquireTurn(settings, 7); err == nil {
		t.Fatal("expected no-capacity for second turn of the same account")
	}
	rel()
	// Capacity released -> can acquire again.
	rel2, err := k.acquireTurn(settings, 7)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	rel2()
}

func TestKernelWorkloadNilSafe(t *testing.T) {
	var k *Kernel
	snap := k.Workload()
	if snap.Active != 0 || len(snap.Accounts) != 0 {
		t.Fatalf("nil kernel workload = %+v", snap)
	}
}

func TestLedgerPendingByAccount(t *testing.T) {
	l := NewLedger(time.Minute)
	err := l.Register(&Handoff{
		Tenant:    AccountTenant(1038),
		AccountID: 1038,
		Tools: []PendingTool{
			{ToolUseID: "toolu_a", Name: "Bash"},
			{ToolUseID: "toolu_b", Name: "Read"},
		},
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := l.Register(&Handoff{
		Tenant:    AccountTenant(1001),
		AccountID: 1001,
		Tools:     []PendingTool{{ToolUseID: "toolu_c", Name: "Bash"}},
	}); err != nil {
		t.Fatalf("register 2: %v", err)
	}
	byAcct := l.PendingByAccount()
	if byAcct[1038] != 1 || byAcct[1001] != 1 {
		t.Fatalf("pending by account = %+v (one handoff counts once even with two tool calls)", byAcct)
	}
	if total := l.PendingTotal(); total != 2 {
		t.Fatalf("pending total = %d", total)
	}
	// Consume one handoff -> it is no longer pending.
	if _, cerr := l.Consume(AccountTenant(1001), "", []slotkernel.SlotToolResult{{ToolUseID: "toolu_c", Content: "ok"}},
		PendingTool{ToolUseID: "toolu_c", Name: "Bash"}); cerr != nil {
		t.Fatalf("consume: %v", cerr)
	}
	if got := l.PendingByAccount()[1001]; got != 0 {
		t.Fatalf("pending for consumed account = %d", got)
	}
	if got := l.PendingTotal(); got != 1 {
		t.Fatalf("pending total after consume = %d", got)
	}
}

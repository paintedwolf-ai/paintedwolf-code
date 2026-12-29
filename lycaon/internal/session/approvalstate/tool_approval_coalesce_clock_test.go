package approvalstate

import (
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/identitykey"
)

func TestToolApprovalCoalesceTimeoutCountsFromReservationCreation(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	waitCalls := make(chan time.Duration, 4)
	releaseWait := make(chan struct{}, 4)

	rt := NewToolApprovalCoalesce()
	rt.now = getNow
	rt.wait = func(ready chan struct{}, d time.Duration) {
		waitCalls <- d
		select {
		case <-ready:
		case <-releaseWait:
		}
	}

	chat := "chat-clock"
	key := "key-clock"

	// Caller A creates reservation 1 at t=0.
	action, _, err := rt.Begin(chat, key)
	if err != nil || action != ToolApprovalCoalesceMint {
		t.Fatalf("caller A Begin: action=%v err=%v", action, err)
	}

	// Caller C starts waiting on reservation 1 at t=0.
	type beginRes struct {
		action ToolApprovalCoalesceBegin
		id     string
		err    error
	}
	callerC := make(chan beginRes, 1)
	go func() {
		a, id, e := rt.Begin(chat, key)
		callerC <- beginRes{action: a, id: id, err: e}
	}()
	if d := <-waitCalls; d != mintWaitTimeout {
		t.Fatalf("first wait duration = %v, want %v", d, mintWaitTimeout)
	}

	// At t=9s, reservation 1 aborts and Caller B creates reservation 2 at t=9s.
	advance(9 * time.Second)
	rt.mu.Lock()
	g := rt.guards(mustChatKey(t, chat))
	oldReady := g.pending[key].ready
	// Replace reservation 1 directly with reservation 2 created at t=9s, then close oldReady.
	g.pending[key] = newMintReservation(getNow())
	rt.mu.Unlock()
	closeReady(oldReady)

	// At t=10s (Caller C has waited 10s total, but reservation 2 is only 1s old),
	// Caller C must wait for reservation 2 rather than stealing it.
	advance(1 * time.Second)
	secondWait := <-waitCalls
	if secondWait != 9*time.Second && secondWait != mintWaitTimeout {
		t.Fatalf("second wait duration = %v, want 9s or 10s", secondWait)
	}

	// Caller B registers reservation 2; Caller C joins cp-b.
	rt.RegisterPending(chat, key, "cp-b", "tc-b")
	got := <-callerC
	if got.err != nil || got.action != ToolApprovalCoalesceJoin || got.id != "cp-b" {
		t.Fatalf("caller C got %+v, want Join cp-b", got)
	}
}

func TestToolApprovalCoalesceAbandonedReservationTimesOutAfter10s(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	waitCalls := make(chan time.Duration, 2)
	releaseWait := make(chan struct{}, 2)

	rt := NewToolApprovalCoalesce()
	rt.now = getNow
	rt.wait = func(ready chan struct{}, d time.Duration) {
		waitCalls <- d
		select {
		case <-ready:
		case <-releaseWait:
		}
	}

	chat := "chat-abandoned"
	key := "key-abandoned"

	// Caller A reserves at t=0 and abandons it.
	action, _, err := rt.Begin(chat, key)
	if err != nil || action != ToolApprovalCoalesceMint {
		t.Fatalf("caller A Begin: action=%v err=%v", action, err)
	}

	callerB := make(chan ToolApprovalCoalesceBegin, 1)
	go func() {
		a, _, _ := rt.Begin(chat, key)
		callerB <- a
	}()
	if d := <-waitCalls; d != mintWaitTimeout {
		t.Fatalf("wait duration = %v, want %v", d, mintWaitTimeout)
	}

	// Advance 10s past reservation creation and release wait: Caller B takes over and mints.
	advance(mintWaitTimeout)
	releaseWait <- struct{}{}
	if got := <-callerB; got != ToolApprovalCoalesceMint {
		t.Fatalf("caller B after 10s abandonment = %v, want Mint", got)
	}
}

func mustChatKey(t *testing.T, raw string) identitykey.Key {
	t.Helper()
	k, err := identitykey.Of(raw)
	if err != nil {
		t.Fatalf("identitykey.Of(%q): %v", raw, err)
	}
	return k
}

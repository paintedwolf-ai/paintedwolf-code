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
	action, _, _, err := rt.Begin(chat, key)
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
		a, id, _, e := rt.Begin(chat, key)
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
	res2 := rt.newMintReservationLocked(getNow())
	g.pending[key] = res2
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
	if !rt.RegisterPending(chat, key, res2.reservationID, "cp-b", "tc-b") {
		t.Fatal("RegisterPending for reservation 2 failed")
	}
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
	action, _, tokA, err := rt.Begin(chat, key)
	if err != nil || action != ToolApprovalCoalesceMint || tokA == 0 {
		t.Fatalf("caller A Begin: action=%v tok=%d err=%v", action, tokA, err)
	}

	type mintRes struct {
		action ToolApprovalCoalesceBegin
		tok    uint64
	}
	callerB := make(chan mintRes, 1)
	go func() {
		a, _, tok, _ := rt.Begin(chat, key)
		callerB <- mintRes{action: a, tok: tok}
	}()
	if d := <-waitCalls; d != mintWaitTimeout {
		t.Fatalf("wait duration = %v, want %v", d, mintWaitTimeout)
	}

	// Advance 10s past reservation creation and release wait: Caller B takes over and mints.
	advance(mintWaitTimeout)
	releaseWait <- struct{}{}
	gotB := <-callerB
	if gotB.action != ToolApprovalCoalesceMint || gotB.tok == 0 || gotB.tok == tokA {
		t.Fatalf("caller B after 10s abandonment = %+v, want Mint with new token", gotB)
	}

	// Late AbortMint and RegisterPending from Caller A must not touch Caller B's reservation.
	rt.AbortMint(chat, key, tokA)
	if rt.RegisterPending(chat, key, tokA, "cp-stale", "tc-a") {
		t.Fatal("stale reservation token unexpectedly registered pending checkpoint")
	}
	if !rt.RegisterPending(chat, key, gotB.tok, "cp-newer", "tc-b") {
		t.Fatal("current reservation token failed to register pending checkpoint")
	}
	joinAction, joinID, _, err := rt.Begin(chat, key)
	if err != nil || joinAction != ToolApprovalCoalesceJoin || joinID != "cp-newer" {
		t.Fatalf("after late updates: action=%v id=%q err=%v, want Join cp-newer", joinAction, joinID, err)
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

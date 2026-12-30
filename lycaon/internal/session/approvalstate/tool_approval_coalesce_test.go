package approvalstate_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
)

func TestToolApprovalCoalesceMintThenJoin(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"
	key := "command\x00/proj\x00{\"command\":\"echo hi\"}"

	action, id, tok, _ := rt.Begin(chat, key)
	if action != approvalstate.ToolApprovalCoalesceMint || id != "" {
		t.Fatalf("first Begin: action=%v id=%q", action, id)
	}
	rt.RegisterPending(chat, key, tok, "cp-shared", "tc-a")

	action, id, _, _ = rt.Begin(chat, key)
	if action != approvalstate.ToolApprovalCoalesceJoin || id != "cp-shared" {
		t.Fatalf("second Begin: action=%v id=%q", action, id)
	}
}

func TestToolApprovalCoalesceAbortMint(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"
	key := "command\x00/proj\x00{}"

	action, _, tok, _ := rt.Begin(chat, key)
	if action != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("Begin: %v", action)
	}
	rt.AbortMint(chat, key, tok)
	action, _, _, _ = rt.Begin(chat, key)
	if action != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("after AbortMint want Mint, got %v", action)
	}
}

func TestToolApprovalCoalesceDistinctActionsFromOneToolCallMintSeparately(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"

	action, _, _, _ := rt.Begin(chat, "key-a")
	if action != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("first: %v", action)
	}
	action, _, _, _ = rt.Begin(chat, "key-b")
	if action != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("distinct exact action must mint separately, got %v", action)
	}
}

func TestToolApprovalCoalesceForgetSession(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"
	key := "key-forget"

	_, _, tok, _ := rt.Begin(chat, key)
	rt.RegisterPending(chat, key, tok, "cp-1", "tc-1")
	rt.ClearPending(chat, key, "cp-1")

	rt.ForgetSession(chat)

	action, _, _, _ := rt.Begin(chat, key)
	if action != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("after ForgetSession want Mint, got %v", action)
	}
}

func TestToolApprovalCoalesceJoinedCount(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"
	key := "key-join"

	_, _, tok, _ := rt.Begin(chat, key)
	rt.RegisterPending(chat, key, tok, "cp-1", "tc-0")
	if got := rt.JoinedCount(chat, key); got != 1 {
		t.Fatalf("after mint RegisterPending JoinedCount=%d want 1", got)
	}

	for i := 1; i <= 40; i++ {
		tc := fmt.Sprintf("tc-%d", i)
		action, id, _, _ := rt.Begin(chat, key)
		if action != approvalstate.ToolApprovalCoalesceJoin || id != "cp-1" {
			t.Fatalf("join %d: action=%v id=%q", i, action, id)
		}
		got := rt.NoteJoin(chat, key, tc)
		if got != i+1 {
			t.Fatalf("NoteJoin count=%d want %d", got, i+1)
		}
	}
	if got := rt.JoinedCount(chat, key); got != 41 {
		t.Fatalf("JoinedCount=%d want 41", got)
	}
	ids := rt.JoinedToolCallIDs(chat, key)
	if len(ids) != 32 {
		t.Fatalf("JoinedToolCallIDs len=%d want 32", len(ids))
	}
	if ids[0] != "tc-0" {
		t.Fatalf("first id=%q want tc-0", ids[0])
	}
}

func TestToolApprovalCoalesceConcurrentBegin(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"
	key := "key-race"

	var wg sync.WaitGroup
	results := make([]approvalstate.ToolApprovalCoalesceBegin, 32)
	ids := make([]string, 32)
	wg.Add(32)
	for i := 0; i < 32; i++ {
		go func(i int) {
			defer wg.Done()
			action, id, tok, _ := rt.Begin(chat, key)
			results[i] = action
			ids[i] = id
			if action == approvalstate.ToolApprovalCoalesceMint {
				rt.RegisterPending(chat, key, tok, "cp-race", fmt.Sprintf("tc-%d", i))
			}
		}(i)
	}
	wg.Wait()

	mints := 0
	joins := 0
	for i, action := range results {
		switch action {
		case approvalstate.ToolApprovalCoalesceMint:
			mints++
		case approvalstate.ToolApprovalCoalesceJoin:
			joins++
			if ids[i] != "cp-race" {
				t.Fatalf("join %d id=%q, want cp-race", i, ids[i])
			}
		}
	}
	if mints != 1 {
		t.Fatalf("mints=%d want 1", mints)
	}
	if joins != 31 {
		t.Fatalf("joins=%d want 31", joins)
	}
}

func TestToolApprovalCoalesceAbortMintWakesOnlyOneSuccessor(t *testing.T) {
	t.Parallel()
	rt := approvalstate.NewToolApprovalCoalesce()
	chat := "chat-1"
	key := "key-abort-handoff"

	action, _, tok, err := rt.Begin(chat, key)
	if err != nil || action != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("initial Begin: action=%v err=%v", action, err)
	}

	const waiters = 8
	var wg sync.WaitGroup
	results := make([]approvalstate.ToolApprovalCoalesceBegin, waiters)
	ids := make([]string, waiters)
	started := make(chan struct{}, waiters)
	wg.Add(waiters)
	for i := range waiters {
		go func(i int) {
			defer wg.Done()
			started <- struct{}{}
			act, id, waiterTok, beginErr := rt.Begin(chat, key)
			if beginErr != nil {
				t.Errorf("waiter %d Begin err=%v", i, beginErr)
				return
			}
			results[i] = act
			ids[i] = id
			if act == approvalstate.ToolApprovalCoalesceMint {
				rt.RegisterPending(chat, key, waiterTok, "cp-recovered", fmt.Sprintf("tc-%d", i))
			}
		}(i)
	}
	for range waiters {
		<-started
	}

	// Abort the initial reservation: exactly one waiter should take over and mint,
	// while all other waiters wait for its reservation and join cp-recovered.
	rt.AbortMint(chat, key, tok)
	wg.Wait()

	mints := 0
	joins := 0
	for i, act := range results {
		switch act {
		case approvalstate.ToolApprovalCoalesceMint:
			mints++
		case approvalstate.ToolApprovalCoalesceJoin:
			joins++
			if ids[i] != "cp-recovered" {
				t.Fatalf("waiter %d join id=%q, want cp-recovered", i, ids[i])
			}
		}
	}
	if mints != 1 || joins != waiters-1 {
		t.Fatalf("mints=%d joins=%d, want 1 mint and %d joins", mints, joins, waiters-1)
	}
}

func TestGrantKeyParity(t *testing.T) {
	t.Parallel()
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "aws s3 rm --recursive s3://x", "z": 1, "a": "first"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: "/proj",
			SessionID:  "s1",
		},
	}
	k1 := hitl.GrantKey(action).String()
	k2 := hitl.GrantKey(action).String()
	if k1 == "" || k1 != k2 {
		t.Fatalf("GrantKey unstable: %q vs %q", k1, k2)
	}
	// Map key order leaves the fingerprint unchanged (json.Marshal sorts keys).
	reordered := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"a": "first", "command": "aws s3 rm --recursive s3://x", "z": 1},
		},
		Scope: hitl.ActionScope{
			ProjectDir: "/proj",
			SessionID:  "s1",
		},
	}
	if hitl.GrantKey(reordered).String() != k1 {
		t.Fatalf("reordered args must share GrantKey: %q vs %q", hitl.GrantKey(reordered).String(), k1)
	}
	changed := action
	changed.Invocation.Args = map[string]any{"command": "echo different"}
	if hitl.GrantKey(changed).String() == k1 {
		t.Fatal("different args must produce a different GrantKey")
	}
	changedBoundary := action
	changedBoundary.Execution.Contained = hitl.Contained{
		FSJailed: true,
		Egress:   hitl.ContainedEgressProxy,
		Roots:    []string{"/proj"},
	}
	if hitl.GrantKey(changedBoundary).String() == k1 {
		t.Fatal("different confinement must produce a different GrantKey")
	}
	// Coalesce consumes the same string the session-grant plane uses.
	rt := approvalstate.NewToolApprovalCoalesce()
	actionBegin, _, tok, _ := rt.Begin("chat", hitl.GrantKey(action).String())
	if actionBegin != approvalstate.ToolApprovalCoalesceMint {
		t.Fatalf("Begin with GrantKey: %v", actionBegin)
	}
	rt.RegisterPending("chat", hitl.GrantKey(action).String(), tok, "cp-1", "tc-1")
	join, id, _, _ := rt.Begin("chat", hitl.GrantKey(reordered).String())
	if join != approvalstate.ToolApprovalCoalesceJoin || id != "cp-1" {
		t.Fatalf("parity join failed: action=%v id=%q", join, id)
	}
}

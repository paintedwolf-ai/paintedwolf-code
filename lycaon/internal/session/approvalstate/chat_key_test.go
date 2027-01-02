package approvalstate_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/approvalstate"
)

var chatlessIDs = []string{"", " ", "\t"}

// Without a chat session, coalescing is refused and no approval state is kept
// that another session lacking one could join.
func TestToolApprovalCoalesceRefusesAChatlessSession(t *testing.T) {
	const key = "grant-key"
	for _, chat := range chatlessIDs {
		rt := approvalstate.NewToolApprovalCoalesce()
		if _, _, _, err := rt.Begin(chat, key); !errors.Is(err, approvalstate.ErrNoChatSession) {
			t.Fatalf("Begin(%q) err = %v", chat, err)
		}
		rt.RegisterPending(chat, key, 0, "cp-1", "tc-1")
		rt.RestorePending(chat, key, "cp-2", 2, []string{"tc-2"})
		if got := rt.NoteJoin(chat, key, "tc-3"); got != 0 {
			t.Fatalf("NoteJoin(%q) = %d", chat, got)
		}
		if got := rt.JoinedCount(chat, key); got != 0 {
			t.Fatalf("JoinedCount(%q) = %d", chat, got)
		}
		if got := rt.JoinedToolCallIDs(chat, key); got != nil {
			t.Fatalf("JoinedToolCallIDs(%q) = %v", chat, got)
		}
		rt.AbortMint(chat, key, 0)
		rt.ClearPending(chat, key, "cp-1")
		rt.ForgetSession(chat)
		for _, other := range chatlessIDs {
			if _, _, _, err := rt.Begin(other, key); err == nil {
				t.Fatalf("Begin(%q) after %q joined shared state", other, chat)
			}
		}
	}
}

// Without a chat session, an ask counts toward the launch totals only, never
// toward another chatless session's repeat counts.
func TestGateRepeatLedgerKeepsNoChatlessRepeats(t *testing.T) {
	const reason = "reason"
	for _, chat := range chatlessIDs {
		ledger := approvalstate.NewGateRepeatLedger()
		ledger.NoteSuppressed(chat, reason, "subject-a")
		first := ledger.NoteAsk(chat, reason, "subject-b")
		second := ledger.NoteAsk(chat, reason, "subject-c")
		for _, snap := range []approvalstate.RepeatSnapshot{first, second} {
			if snap.Count != 0 || snap.Asks != 0 || snap.Suppressed != 0 || len(snap.Subjects) != 0 {
				t.Fatalf("chat %q: repeat state kept: %+v", chat, snap)
			}
		}
		if got := ledger.CountsSinceLaunch()[reason]; got != 3 {
			t.Fatalf("chat %q: launch count = %d, want 3", chat, got)
		}
		ledger.NoteUserIntentBoundary(chat)
		ledger.ForgetSession(chat)
	}
}

// A chat session is required even without coalescing state; with one, a nil
// coalescer mints and a restored card is joined.
func TestToolApprovalCoalesceKeysByChatSession(t *testing.T) {
	var none *approvalstate.ToolApprovalCoalesce
	if _, _, _, err := none.Begin("", "key"); !errors.Is(err, approvalstate.ErrNoChatSession) {
		t.Fatalf("nil coalescer without a chat: %v", err)
	}
	if begin, id, _, err := none.Begin("chat", "key"); begin != approvalstate.ToolApprovalCoalesceMint || id != "" || err != nil {
		t.Fatalf("nil coalescer: %v %q %v", begin, id, err)
	}
	rt := approvalstate.NewToolApprovalCoalesce()
	rt.RestorePending("chat", "key", "cp-1", 2, []string{"tc-1"})
	if begin, id, _, err := rt.Begin("chat", "key"); begin != approvalstate.ToolApprovalCoalesceJoin || id != "cp-1" || err != nil {
		t.Fatalf("restored card: %v %q %v", begin, id, err)
	}
	if begin, _, _, err := rt.Begin("other-chat", "key"); begin != approvalstate.ToolApprovalCoalesceMint || err != nil {
		t.Fatalf("another chat joined a restored card: %v %v", begin, err)
	}
}

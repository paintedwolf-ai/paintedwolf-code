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
		if _, _, err := rt.Begin(chat, key); !errors.Is(err, approvalstate.ErrNoChatSession) {
			t.Fatalf("Begin(%q) err = %v", chat, err)
		}
		rt.RegisterPending(chat, key, "cp-1", "tc-1")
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
		rt.AbortMint(chat, key)
		rt.ClearPending(chat, key)
		rt.ForgetSession(chat)
		for _, other := range chatlessIDs {
			if _, _, err := rt.Begin(other, key); err == nil {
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

package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Distinct rejection codes count toward the absolute cap, not the repeat cap.
func TestNovelBlockedCodeDoesNotSpendTheAllowance(t *testing.T) {
	st := &promptLoopTurnState{}
	for i, code := range []string{
		"SOURCE_EVIDENCE_UNMET_BEFORE_CLOSEOUT",
		"PROGRESS_RECONCILIATION_REQUIRED",
		"DOOM_LOOP_CODE_REPEAT",
	} {
		if st.noteBlockedBatch(code, "") {
			t.Fatalf("closed out on blocked batch %d (%s); each Code was new information", i+1, code)
		}
	}
	if st.consecutiveBlockedBatches != 0 {
		t.Errorf("three distinct Codes charged %d repeats, want 0", st.consecutiveBlockedBatches)
	}
	if st.blockedBatchesThisStreak != 3 {
		t.Errorf("streak counted %d blocked batches, want 3", st.blockedBatchesThisStreak)
	}
}

func TestRepeatedBlockedCodeSpendsTheAllowance(t *testing.T) {
	st := &promptLoopTurnState{}
	if st.noteBlockedBatch("PROGRESS_RECONCILIATION_REQUIRED", "") {
		t.Fatal("closed out on the Code's first appearance")
	}
	for i := 1; i < BlockedLoopRejectCap; i++ {
		if st.noteBlockedBatch("PROGRESS_RECONCILIATION_REQUIRED", "") {
			t.Fatalf("closed out after %d repeats, want %d", i, BlockedLoopRejectCap)
		}
	}
	if !st.noteBlockedBatch("PROGRESS_RECONCILIATION_REQUIRED", "") {
		t.Fatalf("did not close out after %d repeats of one Code", BlockedLoopRejectCap)
	}
}

// Alternating rejection codes still consume the repeat budget.
func TestAlternatingBlockedCodesStillCloseOut(t *testing.T) {
	st := &promptLoopTurnState{}
	closed := false
	for i := 0; i < BlockedLoopAbsoluteCap; i++ {
		code := "PROGRESS_RECONCILIATION_REQUIRED"
		if i%2 == 1 {
			code = "SOURCE_EVIDENCE_UNMET_BEFORE_CLOSEOUT"
		}
		if st.noteBlockedBatch(code, "") {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatalf("alternating two Codes never closed out in %d batches", BlockedLoopAbsoluteCap)
	}
}

// A fresh Code every batch still terminates, on the absolute ceiling.
func TestEveryBatchNovelStillHitsAbsoluteCap(t *testing.T) {
	st := &promptLoopTurnState{}
	for i := 0; i < BlockedLoopAbsoluteCap-1; i++ {
		if st.noteBlockedBatch(distinctCode(i), "") {
			t.Fatalf("closed out at batch %d on all-novel Codes; ceiling is %d", i+1, BlockedLoopAbsoluteCap)
		}
	}
	if !st.noteBlockedBatch(distinctCode(BlockedLoopAbsoluteCap), "") {
		t.Fatalf("all-novel Codes never hit the absolute ceiling of %d", BlockedLoopAbsoluteCap)
	}
}

// A batch that runs clears the streak, so a Code is new again afterwards.
func TestRunningBatchClearsTheStreak(t *testing.T) {
	st := &promptLoopTurnState{}
	st.noteBlockedBatch("PROGRESS_RECONCILIATION_REQUIRED", "")
	st.noteBlockedBatch("PROGRESS_RECONCILIATION_REQUIRED", "")
	if st.consecutiveBlockedBatches != 1 {
		t.Fatalf("consecutiveBlockedBatches = %d, want 1", st.consecutiveBlockedBatches)
	}
	st.clearBlockedStreak()
	if st.noteBlockedBatch("PROGRESS_RECONCILIATION_REQUIRED", ""); st.consecutiveBlockedBatches != 0 {
		t.Errorf("Code was still charged after a batch ran: %d repeats", st.consecutiveBlockedBatches)
	}
	if st.blockedBatchesThisStreak != 1 {
		t.Errorf("streak total = %d after clear, want 1", st.blockedBatchesThisStreak)
	}
}

// The absolute cap leaves room for distinct rejection codes.
func TestAbsoluteCapLeavesRoomForNovelCodes(t *testing.T) {
	if BlockedLoopAbsoluteCap <= BlockedLoopRejectCap {
		t.Fatalf("absolute ceiling %d must sit above the repeat cap %d, or a Code's first appearance is never free",
			BlockedLoopAbsoluteCap, BlockedLoopRejectCap)
	}
}

func distinctCode(i int) string {
	return "CODE_" + string(rune('A'+i%26)) + string(rune('0'+i/26))
}

func TestBlockedLoopParksLiveCommandInsteadOfForcingCloseout(t *testing.T) {
	parked := 0
	closeoutCalls := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Control: ControlDeps{
			ParkBlockedLiveCommands: func(_ context.Context, sessionID string) bool {
				if sessionID != "session-1" {
					t.Fatalf("park session = %q", sessionID)
				}
				parked++
				return true
			},
		},
		Closeout: CloseoutDeps{
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				TurnCloseoutNudge: func(context.Context, *api.Session, prompts.Reader, TurnCloseoutCause) HostNudge {
					closeoutCalls++
					return HostNudge{Content: "must not run"}
				},
			},
		},
	})
	st := &promptLoopTurnState{
		turnStreamState: turnStreamState{
			lastAssistantID:      "draft-1",
			lastAssistantContent: "the command is still running",
			turnsRanThisRun:      8,
		},
	}

	result, err := loop.finalizePromptLoopRun(
		context.Background(),
		&api.Session{ID: "session-1"},
		"session-1", "coordinator", "build it", 16, false,
		loopExitBlockedLoop, PromptRunInput{}, st,
	)
	testutil.FailErr(t, "finalize blocked loop", err)
	if parked != 1 {
		t.Fatalf("park calls = %d want 1", parked)
	}
	if closeoutCalls != 0 {
		t.Fatalf("forced closeout calls = %d want 0", closeoutCalls)
	}
	if result.LastAssistantID != "" || result.LastAssistantContent != "" {
		t.Fatalf("parked result exposed stale draft: %+v", result)
	}
	if !st.turnEndedGuidanceReject {
		t.Fatal("parked blocked turn must end as a handled guidance rejection")
	}
}

func TestFinalizePromptLoopRunFlushesCloseoutPolicyFeedback(t *testing.T) {
	t.Parallel()
	taken := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Inbox: InboxDeps{
			TakePolicyFeedback: func(_ context.Context, sessionID string) ([]api.Message, error) {
				if sessionID != "session-closeout" {
					t.Fatalf("unexpected sessionID %q", sessionID)
				}
				taken++
				return []api.Message{{ID: "pf-1", Role: api.MessageRoleUser, HostSignalID: api.HostSignalPolicyFeedback, Content: "Code: COMPLETION_REPORT_UNGROUNDED"}}, nil
			},
		},
	})
	st := &promptLoopTurnState{
		turnStreamState: turnStreamState{
			lastAssistantID:      "assistant-1",
			lastAssistantContent: "done",
			turnsRanThisRun:      1,
		},
	}
	res, err := loop.finalizePromptLoopRun(
		context.Background(),
		&api.Session{ID: "session-closeout"},
		"session-closeout", "coordinator", "ship it", 16, false,
		loopExitCompleted, PromptRunInput{}, st,
	)
	testutil.FailErr(t, "finalize completed loop", err)
	if taken != 1 {
		t.Fatalf("TakePolicyFeedback calls = %d, want 1", taken)
	}
	if len(st.history) != 1 || st.history[0].ID != "pf-1" {
		t.Fatalf("expected policy feedback appended to closeout history, got %+v", st.history)
	}
	if res.LastAssistantID != "assistant-1" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

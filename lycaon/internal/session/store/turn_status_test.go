package store

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLatestTurnStatus(t *testing.T) {
	st := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	check := func(want TurnStatus) {
		t.Helper()
		got, err := st.Turns.LatestTurnHeadState(ctx, sess.ID)
		testutil.FailErr(t, "read latest turn head state", err)
		if got.Status != want {
			t.Fatalf("status=%q want=%q", got.Status, want)
		}
	}
	check("")
	for _, status := range []TurnStatus{TurnStatusComplete, TurnStatusFailed, TurnStatusInterrupted} {
		execution, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
		testutil.FailErr(t, "begin turn", err)
		check(TurnStatusRunning)
		_, err = st.Turns.FinishTurn(ctx, execution.Turn.ID, execution.Attempt.ID, status, "", "{}", "")
		testutil.FailErr(t, "finish turn", err)
		check(status)
		reopened, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, sess.ID)
		testutil.FailErr(t, "read status from reopened store", err)
		if reopened.Status != status {
			t.Fatalf("reopened status=%q want=%q", reopened.Status, status)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.Turns.LatestTurnHeadState(canceled, sess.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read=%v", err)
	}
}

func TestLatestTurnHeadStateAndContinuationHandoff(t *testing.T) {
	st := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Non-interrupted settlements never record continuation_handoff even if requested.
	for _, status := range []TurnStatus{TurnStatusComplete, TurnStatusFailed} {
		exec, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
		testutil.FailErr(t, "begin turn", err)
		testutil.FailErr(t, "settle turn", st.Turns.SettleTurnWithHandoff(ctx, exec.Turn.ID, exec.Attempt.ID, status, true, "", "{}", "", ""))
		head, err := st.Turns.LatestTurnHeadState(ctx, sess.ID)
		testutil.FailErr(t, "read head state", err)
		if head.Status != status || head.ContinuationHandoff {
			t.Fatalf("%s head = %+v, want handoff=false", status, head)
		}
	}

	// Host-interrupted settlement atomically persists continuation_handoff=true across reopen.
	exec, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin interrupted turn", err)
	testutil.FailErr(t, "settle interrupted with handoff", st.Turns.SettleTurnWithHandoff(ctx, exec.Turn.ID, exec.Attempt.ID, TurnStatusInterrupted, true, "", "", "paused", ""))
	head, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read reopened head state", err)
	if head.Status != TurnStatusInterrupted || !head.ContinuationHandoff {
		t.Fatalf("reopened interrupted head = %+v, want interrupted+handoff", head)
	}

	// ClearContinuationHandoff durably revokes the handoff across reopen.
	testutil.FailErr(t, "clear handoff", st.Turns.ClearContinuationHandoff(ctx, sess.ID))
	cleared, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read cleared head state", err)
	if cleared.Status != TurnStatusInterrupted || cleared.ContinuationHandoff {
		t.Fatalf("cleared head = %+v, want interrupted without handoff", cleared)
	}

	// RecoverTurns and ResumeTurn never retain continuation_handoff=true.
	_, _, err = st.Submissions.PutPromptSubmission(ctx, PromptSubmission{
		ID: "sub-resume-1", SessionID: sess.ID, ProjectID: sess.ProjectID,
		InputDigest: "digest-resume-1", InputJSON: `{}`, Origin: PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID,
	})
	testutil.FailErr(t, "put submission", err)
	exec2, err := st.Turns.BeginTurn(ctx, TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser,
		SubmissionIDs: []string{"sub-resume-1"}, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin second turn", err)
	_, err = st.Turns.RecoverTurns(ctx)
	testutil.FailErr(t, "RecoverTurns", err)
	recovered, err := st.Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read recovered head state", err)
	if recovered.Status != TurnStatusRecovering || recovered.ContinuationHandoff {
		t.Fatalf("recovered head = %+v, want recovering without handoff", recovered)
	}
	resumed, err := st.Turns.BeginTurn(ctx, TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser,
		SubmissionIDs: []string{"sub-resume-1"}, InputJSON: "{}",
	})
	testutil.FailErr(t, "resume turn", err)
	if resumed.Turn.ID != exec2.Turn.ID || resumed.Turn.ContinuationHandoff {
		t.Fatalf("resumed turn = %+v, want id=%s with continuation_handoff=false", resumed.Turn, exec2.Turn.ID)
	}

	// ClearContinuationHandoff on a running turn fences late settlement of that
	// attempt at the write boundary while keeping a later new turn independent.
	exec3, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin fenced turn", err)
	testutil.FailErr(t, "fence running turn", st.Turns.ClearContinuationHandoff(ctx, sess.ID))
	testutil.FailErr(t, "late settle fenced turn", st.Turns.SettleTurnWithHandoff(ctx, exec3.Turn.ID, exec3.Attempt.ID, TurnStatusInterrupted, true, "", "", "paused", ""))
	fencedHead, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read fenced head state", err)
	if fencedHead.Status != TurnStatusInterrupted || fencedHead.ContinuationHandoff {
		t.Fatalf("fenced head = %+v, want interrupted with handoff=false", fencedHead)
	}

	exec4, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin independent next turn", err)
	testutil.FailErr(t, "settle next turn with handoff", st.Turns.SettleTurnWithHandoff(ctx, exec4.Turn.ID, exec4.Attempt.ID, TurnStatusInterrupted, true, "", "", "paused", ""))
	nextHead, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "read next head state", err)
	if nextHead.Status != TurnStatusInterrupted || !nextHead.ContinuationHandoff {
		t.Fatalf("next head = %+v, want interrupted with handoff=true", nextHead)
	}

	// Process loss after person stop fenced a running user turn must settle it
	// as interrupted without handoff in BOTH boot-wide RecoverTurns and
	// session-scoped RecoverTurnsForSession, while keeping normal recovery and
	// subsequent new turns independent.
	for _, tc := range []struct {
		name    string
		recover func(context.Context, string) ([]Turn, error)
	}{
		{
			name:    "boot_recover_turns",
			recover: func(ctx context.Context, _ string) ([]Turn, error) { return st.Turns.RecoverTurns(ctx) },
		},
		{
			name: "session_recover_turns",
			recover: func(ctx context.Context, sessionID string) ([]Turn, error) {
				return st.Turns.RecoverTurnsForSession(ctx, sessionID)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			fenced, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: s.ID, ProjectID: s.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
			testutil.FailErr(t, "begin fenced user turn", err)
			testutil.FailErr(t, "fence running user turn", st.Turns.ClearContinuationHandoff(ctx, s.ID))

			recovering, err := tc.recover(ctx, s.ID)
			testutil.FailErr(t, "recover fenced turn", err)
			for _, rec := range recovering {
				if rec.ID == fenced.Turn.ID {
					t.Fatalf("stopped running turn %s entered recovering list", fenced.Turn.ID)
				}
			}
			headAfter, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, s.ID)
			testutil.FailErr(t, "read head after fenced recovery", err)
			if headAfter.Status != TurnStatusInterrupted || headAfter.ContinuationHandoff {
				t.Fatalf("fenced recovery head = %+v, want interrupted with handoff=false", headAfter)
			}

			// A later unstopped user turn in the same session still recovers normally.
			unstopped, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: s.ID, ProjectID: s.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.core.db, sess.ID, string(TurnOriginUser))}})
			testutil.FailErr(t, "begin unstopped user turn", err)
			recovering2, err := tc.recover(ctx, s.ID)
			testutil.FailErr(t, "recover unstopped turn", err)
			foundUnstopped := false
			for _, rec := range recovering2 {
				if rec.ID == unstopped.Turn.ID {
					foundUnstopped = true
				}
			}
			if !foundUnstopped {
				t.Fatalf("unstopped user turn %s missing from recovering list %+v", unstopped.Turn.ID, recovering2)
			}
			headNormal, err := NewSQL(st.core.db).Turns.LatestTurnHeadState(ctx, s.ID)
			testutil.FailErr(t, "read head after normal recovery", err)
			if headNormal.Status != TurnStatusRecovering || headNormal.ContinuationHandoff {
				t.Fatalf("normal recovery head = %+v, want recovering with handoff=false", headNormal)
			}
		})
	}
}

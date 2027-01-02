package execution_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLiveSessionRecoveryLeavesOtherTurnsBusy(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "turns.db")
	for _, id := range []string{"interrupted", "running"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	_, err := database.ExecContext(ctx, "UPDATE sessions SET status = 'busy'")
	testutil.FailErr(t, "mark live turns", err)
	manager := session.NewHost(store.NewSQL(database), session.Models{Limits: settings.DefaultSessionLimits()}, nil)
	recovery := manager.Stops.Recovery
	assertStatus := func(id string, want api.SessionStatus) {
		t.Helper()
		var got api.SessionStatus
		testutil.FailErr(t, "read persisted session", database.QueryRowContext(ctx, "SELECT status FROM sessions WHERE id = ?", id).Scan(&got))
		if got != want {
			t.Fatalf("%s status = %s, want %s", id, got, want)
		}
	}
	if err := recovery.RecoverSession(ctx, "missing"); !errors.Is(err, store.ErrSessionNotFound) {
		t.Fatalf("recover missing session: %v", err)
	}
	for range 2 {
		testutil.FailErr(t, "recover interrupted turn", recovery.RecoverSession(ctx, "interrupted"))
		assertStatus("interrupted", api.SessionStatusIdle)
		assertStatus("running", api.SessionStatusBusy)
	}
	testutil.FailErr(t, "recover remaining turns on restart", recovery.RecoverOrphanedTurns(ctx))
	assertStatus("interrupted", api.SessionStatusIdle)
	assertStatus("running", api.SessionStatusIdle)
}

func TestLiveSessionRecoveryRepairsOnlyTargetSessionOutputs(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "turns-outputs.db")
	for _, id := range []string{"target", "other"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	st := store.NewSQL(database)

	seedPendingOutput := func(sessionID, msgID, content string) string {
		t.Helper()
		turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{
			SessionID: sessionID,
			ProjectID: testdbseed.DefaultProjectID,
			Origin:    store.TurnOriginUser,
			InputJSON: "{}",

			SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sessionID, string(store.TurnOriginUser))},
		})
		testutil.FailErr(t, "begin turn for "+sessionID, err)
		settled, err := st.Turns.SettleModelOutput(ctx, store.ModelOutput{
			ID:            "out-" + sessionID,
			TurnAttemptID: turn.Attempt.ID,
			SessionID:     sessionID,
			Iteration:     1,
			MessageID:     msgID,
			ProviderID:    "mock",
			Model:         "mock-model",
			Content:       content,
			FinishReason:  "stop",
		})
		testutil.FailErr(t, "settle unprojected model output for "+sessionID, err)
		return settled.ID
	}

	targetOutputID := seedPendingOutput("target", "msg-target", "target recovered reply")
	otherOutputID := seedPendingOutput("other", "msg-other", "other pending reply")

	manager := session.NewHost(st, session.Models{Limits: settings.DefaultSessionLimits()}, nil)
	recovery := manager.Stops.Recovery

	testutil.FailErr(t, "recover target session only", recovery.RecoverSession(ctx, "target"))

	pendingAfterLive, err := st.Turns.ListSessionsWithPendingModelOutputs(ctx, "", 10)
	testutil.FailErr(t, "list pending outputs after live recovery", err)
	if !slices.Equal(pendingAfterLive, []string{"other"}) {
		t.Fatalf("pending outputs after live recovery of target = %+v, want only other (%s)", pendingAfterLive, otherOutputID)
	}
	targetMsg, err := st.Transcript.GetMessage(ctx, "target", "msg-target")
	testutil.FailErr(t, "read repaired target message", err)
	if targetMsg.Content != "target recovered reply" {
		t.Fatalf("target message content = %q, want %q", targetMsg.Content, "target recovered reply")
	}
	if _, err := st.Transcript.GetMessage(ctx, "other", "msg-other"); !errors.Is(err, store.ErrMessageNotFound) {
		t.Fatalf("other session message lookup after target live recovery = %v, want ErrMessageNotFound (target output %s)", err, targetOutputID)
	}

	testutil.FailErr(t, "recover remaining sessions on startup", recovery.RecoverOrphanedTurns(ctx))
	pendingAfterGlobal, err := st.Turns.ListSessionsWithPendingModelOutputs(ctx, "", 10)
	testutil.FailErr(t, "list pending outputs after global recovery", err)
	if len(pendingAfterGlobal) != 0 {
		t.Fatalf("pending outputs after global startup recovery = %+v, want empty", pendingAfterGlobal)
	}
	otherMsg, err := st.Transcript.GetMessage(ctx, "other", "msg-other")
	testutil.FailErr(t, "read repaired other message", err)
	if otherMsg.Content != "other pending reply" {
		t.Fatalf("other message content = %q, want %q", otherMsg.Content, "other pending reply")
	}
}

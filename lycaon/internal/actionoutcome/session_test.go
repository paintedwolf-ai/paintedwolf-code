package actionoutcome

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestStopSettlesPendingOutcomesAndRetainsTrail(t *testing.T) {
	var sessions Sessions
	session := sessions.For("chat")
	other := sessions.For("other")
	_, completed := BeginTurn(t.Context(), session.Turns, "chat", "completed")
	completed.Finish(nil, nil, "")
	_, _ = BeginTurn(t.Context(), other.Turns, "other", "unrelated")

	ctx, action := Capture(t.Context(), api.ContinuationActionFeedback)
	wake := session.Receive(ctx, "chat", 1, "phase_advanced")
	wake.Record(api.WakeStateQueued, "", "", "")
	action.Commit(session, "chat", nil)
	_, pending := BeginTurn(t.Context(), session.Turns, "chat", "pending")

	sessions.Stop("chat")
	pending.Finish(nil, nil, "")
	sessions.Stop("chat")

	// A retained terminal outcome is available even when a caller cannot wait.
	readCtx, cancel := context.WithCancel(t.Context())
	cancel()
	gotWake, err := wake.Await(readCtx)
	wantSteps := []WakeStep{{State: api.WakeStateReceived}, {State: api.WakeStateQueued}, {State: api.WakeStateDropped, Reason: api.WakeReasonUserStopped}}
	if err != nil || gotWake.State != api.WakeStateDropped || gotWake.Reason != api.WakeReasonUserStopped ||
		gotWake.ContinuationID != action.ID() || !slices.Equal(gotWake.Steps, wantSteps) {
		t.Fatalf("stopped wake = %+v, %v", gotWake, err)
	}
	gotTurn, err := session.Turns.Await(readCtx, "pending")
	if err != nil || gotTurn.Outcome != api.TurnOutcomeKindCanceled || gotTurn.CanceledBy != api.TurnCancellationSourceUser || gotTurn.SettledAt.IsZero() {
		t.Fatalf("stopped turn = %+v, %v", gotTurn, err)
	}
	gotAction, err := session.Actions.Await(readCtx, action.ID())
	if err != nil || gotAction.State != api.ContinuationStateNotContinued || gotAction.Reason != api.ContinuationReasonUserInterrupted ||
		gotAction.ResolvedAt == nil || !gotAction.ResolvedAt.Equal(gotTurn.SettledAt) {
		t.Fatalf("stopped continuation = %+v, %v", gotAction, err)
	}
	prior, err := session.Turns.Await(readCtx, "completed")
	if err != nil || prior.Outcome != api.TurnOutcomeKindCompleted {
		t.Fatalf("prior completed turn = %+v, %v", prior, err)
	}
	trail := sessions.Trails()["other"]
	if len(trail.Turns) != 1 || !trail.Turns[0].SettledAt.IsZero() {
		t.Fatalf("unrelated session was settled: %+v", trail)
	}
	if sessions.For("chat") != session || !session.Turns.Open("next", TurnRecord{TurnID: "next"}) {
		t.Fatal("stopping replaced the session or retired its history")
	}
}

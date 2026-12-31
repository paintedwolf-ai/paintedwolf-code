package completioncues_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompletionCueStatePersistsAcrossReadsAndResets(t *testing.T) {
	ctx := t.Context()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	initial, err := repos.CompletionCues.GetCompletionCueState(ctx, sess.ID)
	testutil.FailErr(t, "read missing completion cue state", err)
	if initial != (completioncue.DeliveredState{}) {
		t.Fatalf("expected zero state, got %+v", initial)
	}

	want := completioncue.DeliveredState{
		IntentID:           "intent-1",
		OutcomeDelivered:   true,
		FinalItemDelivered: false,
	}
	testutil.FailErr(t, "save completion cue state", repos.CompletionCues.SaveCompletionCueState(ctx, sess.ID, want))

	got, err := repos.CompletionCues.GetCompletionCueState(ctx, sess.ID)
	testutil.FailErr(t, "read saved completion cue state", err)
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	finalOnly := completioncue.DeliveredState{
		IntentID:           "intent-1",
		OutcomeDelivered:   false,
		FinalItemDelivered: true,
	}
	testutil.FailErr(t, "save final-item-only cue state", repos.CompletionCues.SaveCompletionCueState(ctx, sess.ID, finalOnly))
	got, err = repos.CompletionCues.GetCompletionCueState(ctx, sess.ID)
	testutil.FailErr(t, "read final-item-only cue state", err)
	if got != finalOnly {
		t.Fatalf("final-only got %+v, want %+v", got, finalOnly)
	}

	// Recreate a fresh tracker over the store: same intent must stay suppressed,
	// while a changed intent must reset and emit again.
	tracker := completioncue.NewTracker(repos.CompletionCues)
	tracker.RecordPlanItemCompleted(sess.ID, "run-1", "intent-1")
	zeroPending := func(context.Context) (int, bool) { return 0, true }
	sameIntent := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID:        sess.ID,
		WorkflowRunID:    "run-1",
		IntentID:         "intent-1",
		OrdinaryDecision: true,
		PendingCount:     zeroPending,
	})
	if sameIntent.Code != "" {
		t.Fatalf("expected persisted final-item delivery to suppress same intent, got %+v", sameIntent)
	}

	tracker.RecordPlanItemCompleted(sess.ID, "run-1", "intent-2")
	nextIntent := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID:        sess.ID,
		WorkflowRunID:    "run-1",
		IntentID:         "intent-2",
		OrdinaryDecision: true,
		PendingCount:     zeroPending,
	})
	if nextIntent.Code == "" {
		t.Fatalf("expected changed intent to reset persisted final-item delivery, got %+v", nextIntent)
	}
	testutil.FailErr(t, "commit changed intent decision", tracker.CommitDecision(ctx, nextIntent))
	got, err = repos.CompletionCues.GetCompletionCueState(ctx, sess.ID)
	testutil.FailErr(t, "read committed changed intent cue state", err)
	if got != (completioncue.DeliveredState{IntentID: "intent-2", FinalItemDelivered: true}) {
		t.Fatalf("changed intent persisted state = %+v, want intent-2 final item delivered", got)
	}

	reset := completioncue.DeliveredState{
		IntentID:           "intent-3",
		OutcomeDelivered:   false,
		FinalItemDelivered: false,
	}
	testutil.FailErr(t, "reset completion cue state", repos.CompletionCues.SaveCompletionCueState(ctx, sess.ID, reset))

	got, err = repos.CompletionCues.GetCompletionCueState(ctx, sess.ID)
	testutil.FailErr(t, "read reset completion cue state", err)
	if got != reset {
		t.Fatalf("got %+v, want %+v", got, reset)
	}
}

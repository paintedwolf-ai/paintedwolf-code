package completioncue_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/completioncue"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

type memStore struct {
	states    map[string]completioncue.DeliveredState
	getErr    error
	saveCount int
}

func (m *memStore) GetCompletionCueState(_ context.Context, sessionID string) (completioncue.DeliveredState, error) {
	if m.getErr != nil {
		return completioncue.DeliveredState{}, m.getErr
	}
	if m.states == nil {
		return completioncue.DeliveredState{}, nil
	}
	return m.states[sessionID], nil
}

func (m *memStore) SaveCompletionCueState(_ context.Context, sessionID string, state completioncue.DeliveredState) error {
	m.saveCount++
	if m.states == nil {
		m.states = map[string]completioncue.DeliveredState{}
	}
	m.states[sessionID] = state
	return nil
}

func TestTrackerSelectionLifecycleAndPriority(t *testing.T) {
	ctx := t.Context()
	store := &memStore{}
	tracker := completioncue.NewTracker(store)

	const sessID = "sess-1"
	const intent1 = "intent-1"

	// No event -> no cue.
	b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 3, true },
	})
	if b.Code != "" {
		t.Fatalf("expected no cue without event, got %q", b.Code)
	}
	testutil.FailErr(t, "commit empty decision", tracker.CommitDecision(ctx, b))

	// Eligible completion with 2 pending -> outcome cue.
	tracker.RecordPlanItemCompleted(sessID, "", intent1)
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != policycode.PlanOutcomeCoverage.String() {
		t.Fatalf("expected %q, got %q", policycode.PlanOutcomeCoverage, b.Code)
	}
	testutil.FailErr(t, "commit outcome cue", tracker.CommitDecision(ctx, b))

	// Next decision with no new event -> no replay.
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != "" {
		t.Fatalf("expected no replay on subsequent decision, got %q", b.Code)
	}

	// Another completion still leaving 2 pending -> outcome already delivered.
	tracker.RecordPlanItemCompleted(sessID, "", intent1)
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != "" {
		t.Fatalf("expected outcome cue suppressed after delivery, got %q", b.Code)
	}
	testutil.FailErr(t, "commit suppressed outcome", tracker.CommitDecision(ctx, b))

	// Completion leaving 1 pending -> final item cue.
	tracker.RecordPlanItemCompleted(sessID, "", intent1)
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 1, true },
	})
	if b.Code != policycode.PlanFinalItemCoverage.String() {
		t.Fatalf("expected %q, got %q", policycode.PlanFinalItemCoverage, b.Code)
	}
	testutil.FailErr(t, "commit final item cue", tracker.CommitDecision(ctx, b))

	// Plan expands to 3 pending after final-item cue -> no further cue for same intent.
	tracker.RecordPlanItemCompleted(sessID, "", intent1)
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 3, true },
	})
	if b.Code != "" {
		t.Fatalf("expected suppression after final-item cue even when plan expands, got %q", b.Code)
	}

	// Restart (new tracker over same durable store) preserves delivered bits and infers no new event.
	restarted := completioncue.NewTracker(store)
	b = restarted.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 1, true },
	})
	if b.Code != "" {
		t.Fatalf("expected no cue inferred on restart, got %q", b.Code)
	}
	restarted.RecordPlanItemCompleted(sessID, "", intent1)
	b = restarted.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 1, true },
	})
	if b.Code != "" {
		t.Fatalf("expected delivered bit preserved across restart, got %q", b.Code)
	}

	// New user intent clears both delivered bits and old events.
	const intent2 = "intent-2"
	restarted.RecordPassingCheck(completioncue.CheckFact{
		CheckID: "chk-old", SessionID: sessID, IntentID: intent1,
		SourceRevision: "rev1", SourceRootDigest: "root1",
	})
	b = restarted.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent2, OrdinaryDecision: true,
		PendingCount:        func(context.Context) (int, bool) { return 2, true },
		ConfirmCheckCurrent: func(context.Context, completioncue.CheckFact) bool { return true },
	})
	if b.Code != "" {
		t.Fatalf("expected old-intent check dropped on new intent, got %q", b.Code)
	}
	restarted.RecordPlanItemCompleted(sessID, "", intent2)
	b = restarted.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent2, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != policycode.PlanOutcomeCoverage.String() {
		t.Fatalf("expected fresh outcome cue on new intent, got %q", b.Code)
	}
}

func TestTrackerExpiresUndeliveredEventOnForcedTurn(t *testing.T) {
	ctx := t.Context()
	tracker := completioncue.NewTracker(nil)

	tracker.RecordPlanItemCompleted("sess-1", "", "intent-1")
	// Forced / non-ordinary decision emits nothing and expires the event.
	b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: false,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != "" {
		t.Fatalf("expected no cue on non-ordinary decision, got %q", b.Code)
	}
	testutil.FailErr(t, "commit forced decision", tracker.CommitDecision(ctx, b))

	// Subsequent ordinary decision must not see the expired event.
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != "" {
		t.Fatalf("expected expired event to stay dropped, got %q", b.Code)
	}
}

func TestTrackerFinalItemSuppressesOutcomeOnExpansion(t *testing.T) {
	ctx := t.Context()
	tracker := completioncue.NewTracker(nil)

	// One-item plan receives passing check -> final-item cue without prior outcome cue.
	tracker.RecordPassingCheck(completioncue.CheckFact{
		CheckID: "chk-1", SessionID: "sess-1", IntentID: "intent-1",
		SourceRevision: "rev1", SourceRootDigest: "root1",
	})
	b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: true,
		PendingCount:        func(context.Context) (int, bool) { return 1, true },
		ConfirmCheckCurrent: func(context.Context, completioncue.CheckFact) bool { return true },
	})
	if b.Code != policycode.PlanFinalItemCoverage.String() {
		t.Fatalf("expected %q, got %q", policycode.PlanFinalItemCoverage, b.Code)
	}
	testutil.FailErr(t, "commit final-item cue", tracker.CommitDecision(ctx, b))

	// Even though OutcomeDelivered is false, FinalItemDelivered suppresses outcome cue on expansion.
	tracker.RecordPlanItemCompleted("sess-1", "", "intent-1")
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 2, true },
	})
	if b.Code != "" {
		t.Fatalf("expected outcome cue suppressed after final-item cue, got %q", b.Code)
	}
}

func TestTrackerUsesDecisionTimePendingCountAfterIntermediateChange(t *testing.T) {
	ctx := t.Context()

	t.Run("drops_from_two_to_one_yields_final_item_cue", func(t *testing.T) {
		tracker := completioncue.NewTracker(nil)
		tracker.RecordPlanItemCompleted("sess-1", "", "intent-1")
		// Second progress change before the decision reduces pending from 2 to 1.
		pending := 1
		b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
			SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: true,
			PendingCount: func(context.Context) (int, bool) { return pending, true },
		})
		if b.Code != policycode.PlanFinalItemCoverage.String() {
			t.Fatalf("expected %q for decision-time count 1, got %q", policycode.PlanFinalItemCoverage, b.Code)
		}
	})

	t.Run("drops_to_zero_yields_no_cue", func(t *testing.T) {
		tracker := completioncue.NewTracker(nil)
		tracker.RecordPlanItemCompleted("sess-1", "", "intent-1")
		// Second progress change closes the last item before the decision.
		pending := 0
		b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
			SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: true,
			PendingCount: func(context.Context) (int, bool) { return pending, true },
		})
		if b.Code != "" {
			t.Fatalf("expected no cue when decision-time count is 0, got %q", b.Code)
		}
	})

	t.Run("expands_from_one_to_two_yields_outcome_cue", func(t *testing.T) {
		tracker := completioncue.NewTracker(nil)
		tracker.RecordPlanItemCompleted("sess-1", "", "intent-1")
		// Second progress change adds a new pending item before the decision.
		pending := 2
		b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
			SessionID: "sess-1", IntentID: "intent-1", OrdinaryDecision: true,
			PendingCount: func(context.Context) (int, bool) { return pending, true },
		})
		if b.Code != policycode.PlanOutcomeCoverage.String() {
			t.Fatalf("expected %q for decision-time count 2, got %q", policycode.PlanOutcomeCoverage, b.Code)
		}
	})
}

func TestLatePassingCheckFromEarlierIntentDoesNotClobberCurrentCheck(t *testing.T) {
	ctx := t.Context()
	store := &memStore{}
	tracker := completioncue.NewTracker(store)

	const sessID = "sess-late"
	const intent1 = "intent-1"
	const intent2 = "intent-2"

	// Record a passing check for the current request intent-2.
	tracker.RecordPassingCheck(completioncue.CheckFact{
		CheckID:   "chk-current",
		SessionID: sessID,
		IntentID:  intent2,
	})

	// A late passing check from the earlier request intent-1 arrives afterward.
	tracker.RecordPassingCheck(completioncue.CheckFact{
		CheckID:   "chk-late",
		SessionID: sessID,
		IntentID:  intent1,
	})

	// Selecting for intent-2 must still see chk-current instead of losing it to chk-late.
	var confirmedID string
	b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID:        sessID,
		IntentID:         intent2,
		OrdinaryDecision: true,
		PendingCount:     func(context.Context) (int, bool) { return 1, true },
		ConfirmCheckCurrent: func(_ context.Context, check completioncue.CheckFact) bool {
			confirmedID = check.CheckID
			return true
		},
	})
	if confirmedID != "chk-current" {
		t.Fatalf("confirmed check = %q, want chk-current", confirmedID)
	}
	if b.Code != policycode.PlanFinalItemCoverage.String() {
		t.Fatalf("selected cue = %q, want %q", b.Code, policycode.PlanFinalItemCoverage)
	}
}

func TestFailedStoreReadDoesNotOverwritePersistedCueState(t *testing.T) {
	ctx := t.Context()
	const sessID = "sess-read-fail"
	const intent1 = "intent-1"

	persisted := completioncue.DeliveredState{
		IntentID:           intent1,
		OutcomeDelivered:   true,
		FinalItemDelivered: true,
	}
	store := &memStore{
		states: map[string]completioncue.DeliveredState{sessID: persisted},
		getErr: errors.New("transient store read failure"),
	}
	tracker := completioncue.NewTracker(store)

	tracker.RecordPlanItemCompleted(sessID, "", intent1)
	b := tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 1, true },
	})
	if b.Code != "" {
		t.Fatalf("selected cue on failed read = %q, want empty", b.Code)
	}
	testutil.FailErr(t, "commit after failed read", tracker.CommitDecision(ctx, b))
	if store.saveCount != 0 {
		t.Fatalf("SaveCompletionCueState called %d times after failed read, want 0", store.saveCount)
	}
	if got := store.states[sessID]; got != persisted {
		t.Fatalf("persisted state = %+v, want %+v", got, persisted)
	}

	// Once the store recovers, the tracker reloads the persisted delivered state.
	store.getErr = nil
	tracker.RecordPlanItemCompleted(sessID, "", intent1)
	b = tracker.SelectForDecision(ctx, completioncue.SelectInput{
		SessionID: sessID, IntentID: intent1, OrdinaryDecision: true,
		PendingCount: func(context.Context) (int, bool) { return 1, true },
	})
	if b.Code != "" {
		t.Fatalf("selected cue after store recovery = %q, want empty (already delivered)", b.Code)
	}
}

package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAllWorkersIdleWatchRespectsInterruptsAndUnknown(t *testing.T) {
	database := testdbfixture.Open(t, "watch_whole_set.db")
	testdbseed.InsertSession(t, database, "parent-w1", testdbseed.DefaultProjectID)
	store := NewStore(database, nil)
	ctx := t.Context()
	expires := time.Now().UTC().Add(5 * time.Minute)

	var currentSnap WorkerWatchStateSnapshot
	var lookupErr error
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		return currentSnap, lookupErr
	})

	owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-w1"}

	// 1. Read failure on initial snapshot returns error and never fabricates idle.
	lookupErr = errors.New("worker read failed")
	_, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	if err == nil {
		t.Fatal("expected error when coordinator state lookup fails")
	}

	// 2. Pending decision interrupts immediately with decision_pending, never all_workers_idle satisfied.
	lookupErr = nil
	currentSnap = WorkerWatchStateSnapshot{
		HasWorkerCycle:           true,
		AllWorkersIdle:           false,
		WholeSetInterruptReason:  wholeSetInterruptDecision,
		WholeSetInterruptHandles: []string{"worker-ask"},
	}
	regDec, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register decision watch", err)
	selDec, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{regDec.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{SessionID: owner.SessionID, ProjectID: owner.ProjectID, Deadline: time.Now().UTC().Add(time.Minute)},
	})
	testutil.FailErr(t, "SelectOrPark decision", err)
	if selDec.Parked {
		t.Fatal("expected immediate decision interrupt, not parked")
	}
	if len(selDec.Matches) != 1 || selDec.Matches[0].SourceKind != "worker_decision_needed" || selDec.Matches[0].Outcome != wholeSetInterruptDecision {
		t.Fatalf("unexpected decision matches: %+v", selDec.Matches)
	}

	// 3. Actionable failed prerequisite interrupts with prerequisite_action_required, never all_workers_idle satisfied.
	currentSnap = WorkerWatchStateSnapshot{
		HasWorkerCycle:           true,
		AllWorkersIdle:           false,
		WholeSetInterruptReason:  wholeSetInterruptPrerequisiteAction,
		WholeSetInterruptHandles: []string{"dependent-1"},
	}
	regPre, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register prerequisite watch", err)
	selPre, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{regPre.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{SessionID: owner.SessionID, ProjectID: owner.ProjectID, Deadline: time.Now().UTC().Add(time.Minute)},
	})
	testutil.FailErr(t, "SelectOrPark prerequisite", err)
	if selPre.Parked {
		t.Fatal("expected immediate prerequisite interrupt, not parked")
	}
	if len(selPre.Matches) != 1 || selPre.Matches[0].SourceKind != wholeSetInterruptPrerequisiteAction || selPre.Matches[0].Outcome != wholeSetInterruptPrerequisiteAction {
		t.Fatalf("unexpected prerequisite matches: %+v", selPre.Matches)
	}

	// 4. Parked worker stays armed; unknown live event never settles; real idle settles once.
	currentSnap = WorkerWatchStateSnapshot{HasWorkerCycle: true, AllWorkersIdle: false}
	regLive, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register live watch", err)
	selPark, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{regLive.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{SessionID: owner.SessionID, ProjectID: owner.ProjectID, Deadline: time.Now().UTC().Add(time.Minute)},
	})
	testutil.FailErr(t, "SelectOrPark park", err)
	if !selPark.Parked {
		t.Fatal("expected watch to park while worker is parked")
	}

	// Unknown event must not settle the watch.
	claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:            "state",
		AllWorkersIdle:  true, // even if caller erroneously set true, WholeSetUnknown blocks it
		WholeSetUnknown: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent unknown", err)
	if claimed {
		t.Fatal("unknown event must never settle all_workers_idle watch")
	}

	// True idle event settles the watch.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:           "state",
		AllWorkersIdle: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent idle", err)
	if !claimed {
		t.Fatal("expected true all_workers_idle event to settle watch")
	}
}

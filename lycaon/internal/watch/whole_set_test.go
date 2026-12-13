package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func bumpWatchParentGen(t *testing.T, database *db.Store, parentID string) int64 {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "BeginTx", err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), `INSERT INTO worker_parent_generations (parent_session_id, generation)
		VALUES (?, 1)
		ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1`,
		parentID)
	testutil.FailErr(t, "bump worker_parent_generations", err)
	gen, err := workerrecords.ParentGenerationFromTx(t.Context(), tx, parentID)
	testutil.FailErr(t, "ParentGenerationFromTx", err)
	testutil.FailErr(t, "Commit", tx.Commit())
	return gen
}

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

func TestAllWorkersIdleWatchGenerationGuardInitialAndRescanRaces(t *testing.T) {
	database := testdbfixture.Open(t, "watch_gen_race.db")
	testdbseed.InsertSession(t, database, "parent-gen-race", testdbseed.DefaultProjectID)
	store := NewStore(database, nil)
	ctx := t.Context()
	owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-gen-race"}
	expires := time.Now().UTC().Add(5 * time.Minute)

	// 1. Initial match race: observe idle at gen1, then a new ordinal bumps
	//    generation to gen2 before Register commits -> must roll back, retry,
	//    and leave no stale all_workers_idle winner on SelectOrPark.
	gen1 := bumpWatchParentGen(t, database, owner.SessionID)
	calls := 0
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		calls++
		if calls == 1 {
			// Concurrent new ordinal admitted right after snapshot read at gen1.
			_ = bumpWatchParentGen(t, database, owner.SessionID)
			return WorkerWatchStateSnapshot{
				HasWorkerCycle:      true,
				AllWorkersIdle:      true,
				ParentGeneration:    gen1,
				HasParentGeneration: true,
			}, nil
		}
		return WorkerWatchStateSnapshot{
			HasWorkerCycle:      true,
			AllWorkersIdle:      false,
			ParentGeneration:    gen1 + 1,
			HasParentGeneration: true,
		}, nil
	})

	regInit, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register initial race", err)
	if calls != 2 {
		t.Fatalf("lookup calls = %d, want 2 (retry after generation mismatch)", calls)
	}
	if regInit.PendingMatches != 0 {
		t.Fatalf("PendingMatches = %d, want 0 (no stale initial all_workers_idle)", regInit.PendingMatches)
	}
	selInit, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{regInit.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{SessionID: owner.SessionID, ProjectID: owner.ProjectID, Deadline: expires},
	})
	testutil.FailErr(t, "SelectOrPark initial race", err)
	if !selInit.Parked {
		t.Fatalf("expected watch to park with no stale winner, got winner=%+v", selInit.Winner)
	}

	// 2. Event rescan race: producer observed idle at stale gen1+1, then a new
	//    ordinal bumps generation to gen1+2 before RecordWorkerEvent commits ->
	//    RecordWorkerEvent must NOT record a stale match or wake the parked lease.
	staleGen := gen1 + 1
	freshGen := bumpWatchParentGen(t, database, owner.SessionID)
	claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                "state",
		AllWorkersIdle:      true,
		ParentGeneration:    staleGen,
		HasParentGeneration: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent stale", err)
	if claimed {
		t.Fatal("stale all_workers_idle event must not commit after new ordinal advanced generation")
	}

	// SelectOrPark must still see no pending match on the watch.
	selAfterStale, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{regInit.Handle},
		AllowPark: false,
	})
	testutil.FailErr(t, "SelectOrPark after stale rescan", err)
	if len(selAfterStale.Matches) != 0 {
		t.Fatalf("expected 0 matches after stale rescan, got %+v", selAfterStale.Matches)
	}

	// 3. Unrelated non-worker watch still commits and delivers cleanly despite
	//    worker generation changes.
	regProc, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: ConditionProcessDone, Handles: []string{"cmd-unrelated"}}},
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register unrelated process watch", err)
	_, ok, err := store.RecordMatch(ctx, regProc.WatchID, MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: "proc:cmd-unrelated",
		Outcome:      "satisfied",
		Evidence:     map[string]any{"kind": ConditionProcessDone, "handle": "cmd-unrelated"},
	}, nil)
	testutil.FailErr(t, "RecordMatch unrelated process watch", err)
	if !ok {
		t.Fatal("expected unrelated non-worker watch match to commit")
	}
	selProc, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{regProc.Handle},
		AllowPark: false,
	})
	testutil.FailErr(t, "SelectOrPark unrelated process watch", err)
	if len(selProc.Matches) != 1 || selProc.Matches[0].SourceKind != ConditionProcessDone {
		t.Fatalf("expected unrelated process_done match, got %+v", selProc.Matches)
	}

	// 4. Fresh all_workers_idle event at freshGen commits cleanly.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                "state",
		AllWorkersIdle:      true,
		ParentGeneration:    freshGen,
		HasParentGeneration: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent fresh", err)
	if !claimed {
		t.Fatal("expected fresh all_workers_idle event at current generation to commit")
	}
}

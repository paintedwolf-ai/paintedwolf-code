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
	"github.com/lycaon/lycaon/pkg/api"
)

func bumpWatchParentGen(t *testing.T, database *db.Store, parentID string) int64 {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "BeginTx", err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET worker_generation = worker_generation + 1 WHERE id = ?`, parentID)
	testutil.FailErr(t, "bump sessions.worker_generation", err)
	gen, err := awaitstore.ParentGenerationFromTx(t.Context(), tx, parentID)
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

func TestAllWorkersIdleBusyToIdleRegistrationRace(t *testing.T) {
	database := testdbfixture.Open(t, "watch_busy_to_idle_race.db")
	testdbseed.InsertSession(t, database, "parent-busy-idle", testdbseed.DefaultProjectID)
	store := NewStore(database, nil)
	ctx := t.Context()
	owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-busy-idle"}
	expires := time.Now().UTC().Add(5 * time.Minute)

	gen1 := bumpWatchParentGen(t, database, owner.SessionID)
	calls := 0
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		calls++
		if calls == 1 {
			// Last worker finishes and bumps generation BEFORE Register commits!
			_ = bumpWatchParentGen(t, database, owner.SessionID)
			return WorkerWatchStateSnapshot{
				HasWorkerCycle:      true,
				AllWorkersIdle:      false,
				ParentGeneration:    gen1,
				HasParentGeneration: true,
			}, nil
		}
		return WorkerWatchStateSnapshot{
			HasWorkerCycle:      true,
			AllWorkersIdle:      true,
			ParentGeneration:    gen1 + 1,
			HasParentGeneration: true,
		}, nil
	})

	reg, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register busy-to-idle race", err)
	if calls != 2 {
		t.Fatalf("lookup calls = %d, want 2 (retry after busy-to-idle generation bump)", calls)
	}
	if reg.PendingMatches != 1 {
		t.Fatalf("PendingMatches = %d, want 1 (must not miss idle transition during Register)", reg.PendingMatches)
	}
	sel, err := store.SelectOrPark(ctx, SelectRequest{
		Owner:     owner,
		Handles:   []string{reg.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{SessionID: owner.SessionID, ProjectID: owner.ProjectID, Deadline: expires},
	})
	testutil.FailErr(t, "SelectOrPark busy-to-idle", err)
	if sel.Parked || len(sel.Matches) != 1 || sel.Matches[0].SourceKind != "all_workers_idle" || sel.Matches[0].Outcome != "satisfied" {
		t.Fatalf("expected immediate all_workers_idle match, got parked=%v matches=%+v", sel.Parked, sel.Matches)
	}
}

func TestAllWorkersIdleDelayedOldBusyAndInterruptNeverRearmCursor(t *testing.T) {
	database := testdbfixture.Open(t, "watch_delayed_rearm.db")
	testdbseed.InsertSession(t, database, "parent-delayed-rearm", testdbseed.DefaultProjectID)
	store := NewStore(database, nil)
	ctx := t.Context()
	owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-delayed-rearm"}
	expires := time.Now().UTC().Add(5 * time.Minute)

	gen1 := bumpWatchParentGen(t, database, owner.SessionID)
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		return WorkerWatchStateSnapshot{
			HasWorkerCycle:      true,
			AllWorkersIdle:      false,
			ParentGeneration:    gen1,
			HasParentGeneration: true,
		}, nil
	})

	// Repeating watch stays live across episodes so level cursor rearming is observable.
	reg, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Repeat:     true,
		ExpiresAt:  expires,
	})
	testutil.FailErr(t, "Register repeating watch", err)

	// Episode 1: workers reach idle at gen2 -> commits once and disarms level cursor.
	gen2 := bumpWatchParentGen(t, database, owner.SessionID)
	claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                "state",
		AllWorkersIdle:      true,
		ParentGeneration:    gen2,
		HasParentGeneration: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent idle ep1", err)
	if !claimed {
		t.Fatal("expected episode 1 idle match to commit")
	}
	sel1, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark ep1", err)
	if len(sel1.Matches) != 1 || sel1.Matches[0].SourceKind != "all_workers_idle" {
		t.Fatalf("expected 1 ep1 match, got %+v", sel1.Matches)
	}

	// Delayed old busy event from stale gen1 must NOT rearm the cursor.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                "state",
		AllWorkersIdle:      false,
		ParentGeneration:    gen1,
		HasParentGeneration: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent delayed busy", err)
	if claimed {
		t.Fatal("delayed busy must not claim")
	}

	// Delayed old decision interrupt from stale gen1 must NOT rearm the cursor or emit a match.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                     "state",
		JobID:                    "job-old-ask",
		AllWorkersIdle:           false,
		WholeSetInterruptReason:  wholeSetInterruptDecision,
		WholeSetInterruptHandles: []string{"old-worker"},
		ParentGeneration:         gen1,
		HasParentGeneration:      true,
	})
	testutil.FailErr(t, "RecordWorkerEvent delayed interrupt", err)
	if claimed {
		t.Fatal("delayed interrupt at stale generation must not commit or rearm")
	}

	// Unchanged idle event at gen2 must NOT emit a second episode because cursor stayed disarmed.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                "state",
		AllWorkersIdle:      true,
		ParentGeneration:    gen2,
		HasParentGeneration: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent unchanged idle", err)
	if claimed {
		t.Fatal("unchanged idle at gen2 must not emit a second episode after stale busy/interrupt")
	}

	// Verify durable cursor state and zero additional pending matches.
	regs, err := liveSessionWatches(store, ctx, owner.SessionID)
	testutil.FailErr(t, "liveSessionWatches", err)
	if len(regs) != 1 {
		t.Fatalf("live watches = %d, want 1", len(regs))
	}
	if got := regs[0].Cursors[levelArmedCursorKey("all_workers_idle", 0)]; got != "false" {
		t.Fatalf("durable armed cursor = %q, want \"false\"", got)
	}
	if got := regs[0].Cursors[levelEpisodeCursorKey("all_workers_idle", 0)]; got != "1" {
		t.Fatalf("durable episode cursor = %q, want \"1\"", got)
	}
	sel2, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark after stale events", err)
	if len(sel2.Matches) != 0 {
		t.Fatalf("expected 0 extra deliveries, got %+v", sel2.Matches)
	}
}

func TestWholeSetReplayMixedAlternatives(t *testing.T) {
	mixedConds := []awaitstore.Condition{
		{Kind: "all_workers_idle"},
		{Kind: "overlay_promote_pending"},
		{Kind: "scan_done"},
	}

	newFixture := func(t *testing.T, name string) (*db.Store, *Store, Owner, time.Time) {
		t.Helper()
		database := testdbfixture.Open(t, name+".db")
		parentID := "parent-" + name
		testdbseed.InsertSession(t, database, parentID, testdbseed.DefaultProjectID)
		return database, NewStore(database, nil), Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parentID}, time.Now().UTC().Add(5 * time.Minute)
	}

	setSnapshots := func(store *Store, steps ...func() WorkerWatchStateSnapshot) {
		idx := 0
		store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			if idx >= len(steps) {
				return steps[len(steps)-1](), nil
			}
			snap := steps[idx]()
			idx++
			return snap, nil
		})
	}

	t.Run("one_shot_prerequisite_interrupt", func(t *testing.T) {
		database, store, owner, expires := newFixture(t, "replay_oneshot")
		ctx := t.Context()
		genInitial := bumpWatchParentGen(t, database, owner.SessionID)
		setSnapshots(store,
			func() WorkerWatchStateSnapshot {
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:      true,
					AllWorkersIdle:      false,
					ParentGeneration:    genInitial,
					HasParentGeneration: true,
				}
			},
			func() WorkerWatchStateSnapshot {
				genPrereq := bumpWatchParentGen(t, database, owner.SessionID)
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:           true,
					AllWorkersIdle:           false,
					WholeSetInterruptReason:  wholeSetInterruptPrerequisiteAction,
					WholeSetInterruptHandles: []string{"worker-prereq"},
					ParentGeneration:         genPrereq,
					HasParentGeneration:      true,
				}
			},
		)

		reg, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: mixedConds,
			Repeat:     false,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register one-shot mixed watch", err)
		sel, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark one-shot mixed watch", err)
		if len(sel.Matches) != 1 || sel.Matches[0].SourceKind != wholeSetInterruptPrerequisiteAction || sel.Matches[0].Outcome != wholeSetInterruptPrerequisiteAction {
			t.Fatalf("one-shot replay matches = %+v, want single %q", sel.Matches, wholeSetInterruptPrerequisiteAction)
		}
	})

	t.Run("stale_generation_rejected", func(t *testing.T) {
		database, store, owner, expires := newFixture(t, "replay_stale")
		ctx := t.Context()
		genObserved := bumpWatchParentGen(t, database, owner.SessionID)
		setSnapshots(store,
			func() WorkerWatchStateSnapshot {
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:      true,
					AllWorkersIdle:      false,
					ParentGeneration:    genObserved,
					HasParentGeneration: true,
				}
			},
			func() WorkerWatchStateSnapshot {
				_ = bumpWatchParentGen(t, database, owner.SessionID)
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:      true,
					AllWorkersIdle:      true,
					ParentGeneration:    genObserved,
					HasParentGeneration: true,
				}
			},
		)

		reg, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: mixedConds,
			Repeat:     false,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register stale-replay watch", err)
		sel, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark stale-replay watch", err)
		if len(sel.Matches) != 0 {
			t.Fatalf("stale replay presented matches = %+v, want 0", sel.Matches)
		}
	})

	t.Run("repeat_decision_rearm_and_new_episode", func(t *testing.T) {
		database, store, owner, expires := newFixture(t, "replay_repeat")
		ctx := t.Context()
		genIdle1 := bumpWatchParentGen(t, database, owner.SessionID)
		var genDecision int64
		setSnapshots(store,
			func() WorkerWatchStateSnapshot {
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:        true,
					AllWorkersIdle:        true,
					OverlayPromotePending: true,
					CompletedScans:        []ScanCompletionFact{{ScanID: "scan-1", Status: "completed"}},
					ParentGeneration:      genIdle1,
					HasParentGeneration:   true,
				}
			},
			func() WorkerWatchStateSnapshot {
				genDecision = bumpWatchParentGen(t, database, owner.SessionID)
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:           true,
					AllWorkersIdle:           false,
					OverlayPromotePending:    true,
					CompletedScans:           []ScanCompletionFact{{ScanID: "scan-1", Status: "completed"}},
					WholeSetInterruptReason:  wholeSetInterruptDecision,
					WholeSetInterruptHandles: []string{"worker-ask"},
					ParentGeneration:         genDecision,
					HasParentGeneration:      true,
				}
			},
		)

		reg, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: mixedConds,
			Repeat:     true,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register repeat mixed watch", err)
		sel1, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark repeat mixed watch", err)
		seen := map[string]int{}
		for _, m := range sel1.Matches {
			seen[m.SourceKind+":"+m.Outcome]++
		}
		if seen["all_workers_idle:satisfied"] != 1 ||
			seen["overlay_promote_pending:satisfied"] != 1 ||
			seen["scan_done:satisfied"] != 1 ||
			seen["worker_decision_needed:"+wholeSetInterruptDecision] != 1 ||
			len(sel1.Matches) != 4 {
			t.Fatalf("repeat mixed replay matches = %+v (counts=%v), want 1 each of idle, overlay, scan_done, decision_pending", sel1.Matches, seen)
		}

		// Stale idle event from genIdle1 must not commit ep2 after genDecision opened.
		staleClaimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle1,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent stale idle", err)
		if staleClaimed {
			t.Fatal("stale idle from genIdle1 must not commit after genDecision")
		}

		// Resolving the decision advances generation; fresh idle commits ep2.
		genIdle2 := bumpWatchParentGen(t, database, owner.SessionID)
		claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle2,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent repeat ep2", err)
		if !claimed {
			t.Fatal("expected rearmed repeat mixed watch to emit all_workers_idle ep2")
		}
		sel2, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark repeat ep2", err)
		if len(sel2.Matches) != 1 || sel2.Matches[0].SourceKind != "all_workers_idle" {
			t.Fatalf("repeat ep2 matches = %+v, want single all_workers_idle", sel2.Matches)
		}

		// Older decision interrupt from genDecision must not rearm or duplicate ep2.
		staleInterrupt, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-stale-ask",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-ask"},
			ParentGeneration:         genDecision,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent stale interrupt", err)
		if staleInterrupt {
			t.Fatal("stale interrupt from genDecision must not commit or rearm after genIdle2")
		}
		dupIdle, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle2,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent duplicate idle", err)
		if dupIdle {
			t.Fatal("unchanged idle at genIdle2 must not duplicate ep2 after stale interrupt")
		}
	})
}

func TestWholeSetInterruptIdentityAcrossLifecycle(t *testing.T) {
	t.Run("unchanged_initial_replay_event_and_unrelated_generation_dedupe_then_fresh_same_handle_rearms", func(t *testing.T) {
		database := testdbfixture.Open(t, "watch_interrupt_identity.db")
		parentID := "parent-interrupt-identity"
		testdbseed.InsertSession(t, database, parentID, testdbseed.DefaultProjectID)
		store := NewStore(database, nil)
		ctx := t.Context()
		owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parentID}
		expires := time.Now().UTC().Add(5 * time.Minute)

		genOpen1 := bumpWatchParentGen(t, database, owner.SessionID)
		// Initial registration and post-subscription replay both observe the same open decision (replay supplies no JobID).
		store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{
				HasWorkerCycle:           true,
				AllWorkersIdle:           false,
				WholeSetInterruptReason:  wholeSetInterruptDecision,
				WholeSetInterruptHandles: []string{"worker-a"},
				ParentGeneration:         genOpen1,
				HasParentGeneration:      true,
			}, nil
		})
		reg, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register repeat watch with initial decision", err)

		// Live event with JobID for the exact same open decision must not duplicate.
		claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-a-1",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-a"},
			ParentGeneration:         genOpen1,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent same decision with job metadata", err)
		if claimed {
			t.Fatal("unchanged pending decision with job metadata must not duplicate initial observation")
		}

		// Unrelated generation advance while the same decision remains open must also not duplicate.
		genUnrelated := bumpWatchParentGen(t, database, owner.SessionID)
		claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-b-unrelated",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-a"},
			ParentGeneration:         genUnrelated,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent same decision after unrelated generation bump", err)
		if claimed {
			t.Fatal("unchanged pending decision across unrelated generation bump must not duplicate")
		}

		sel1, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark first decision episode", err)
		if len(sel1.Matches) != 1 || sel1.Matches[0].SourceKind != "worker_decision_needed" || sel1.Matches[0].Outcome != wholeSetInterruptDecision {
			t.Fatalf("first decision matches = %+v, want exactly 1 %q", sel1.Matches, wholeSetInterruptDecision)
		}

		// Decision resolves and workers settle to idle (ep1, disarmed); stale busy must not clear or rearm.
		genIdle1 := bumpWatchParentGen(t, database, owner.SessionID)
		claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle1,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent idle after resolution", err)
		if !claimed {
			t.Fatal("expected idle ep1 after decision resolution")
		}
		selIdle1, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark idle ep1", err)
		if len(selIdle1.Matches) != 1 || selIdle1.Matches[0].SourceKind != "all_workers_idle" {
			t.Fatalf("idle ep1 matches = %+v, want single all_workers_idle", selIdle1.Matches)
		}

		// Stale interrupt from genOpen1 cannot emit or rearm idle.
		claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-a-1",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-a"},
			ParentGeneration:         genOpen1,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent stale interrupt", err)
		if claimed {
			t.Fatal("stale interrupt from genOpen1 must not emit or rearm")
		}

		// Fresh distinct decision for the SAME worker handle at a new generation must emit ep2 and rearm idle.
		genOpen2 := bumpWatchParentGen(t, database, owner.SessionID)
		claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-a-2",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-a"},
			ParentGeneration:         genOpen2,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent fresh same-handle decision", err)
		if !claimed {
			t.Fatal("fresh same-handle decision after resolution must emit new episode and rearm")
		}
		sel2, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark second decision episode", err)
		if len(sel2.Matches) != 1 || sel2.Matches[0].OccurrenceID == sel1.Matches[0].OccurrenceID {
			t.Fatalf("second decision matches = %+v, want distinct occurrence from %q", sel2.Matches, sel1.Matches[0].OccurrenceID)
		}

		// Because the fresh decision rearmed idle, settling to idle at genIdle2 fires ep2.
		genIdle2 := bumpWatchParentGen(t, database, owner.SessionID)
		claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle2,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent idle ep2", err)
		if !claimed {
			t.Fatal("expected idle ep2 after fresh decision rearmed all_workers_idle")
		}
		selIdle2, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark idle ep2", err)
		if len(selIdle2.Matches) != 1 || selIdle2.Matches[0].SourceKind != "all_workers_idle" {
			t.Fatalf("idle ep2 matches = %+v, want single all_workers_idle", selIdle2.Matches)
		}
	})

	t.Run("independent_alternatives_track_interrupt_episodes_independently", func(t *testing.T) {
		database := testdbfixture.Open(t, "watch_interrupt_alts.db")
		parentID := "parent-interrupt-alts"
		testdbseed.InsertSession(t, database, parentID, testdbseed.DefaultProjectID)
		store := NewStore(database, nil)
		ctx := t.Context()
		owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parentID}
		expires := time.Now().UTC().Add(5 * time.Minute)

		gen1 := bumpWatchParentGen(t, database, owner.SessionID)
		store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{
				HasWorkerCycle:      true,
				AllWorkersIdle:      false,
				ParentGeneration:    gen1,
				HasParentGeneration: true,
			}, nil
		})
		reg, err := store.Register(ctx, RegisterRequest{
			Owner: owner,
			Conditions: []awaitstore.Condition{
				{Kind: "all_workers_idle"},
				{Kind: "scan_done"},
				{Kind: "all_workers_idle"},
			},
			Repeat:    true,
			ExpiresAt: expires,
		})
		testutil.FailErr(t, "Register multi-alt watch", err)

		genPrereq := bumpWatchParentGen(t, database, owner.SessionID)
		claimed, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-prereq",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptPrerequisiteAction,
			WholeSetInterruptHandles: []string{"worker-p"},
			ParentGeneration:         genPrereq,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent prerequisite on multi-alt watch", err)
		if !claimed {
			t.Fatal("expected prerequisite interrupt to match independent alternatives")
		}
		sel, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{reg.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark multi-alt watch", err)
		if len(sel.Matches) != 2 || sel.Matches[0].OccurrenceID == sel.Matches[1].OccurrenceID {
			t.Fatalf("multi-alt matches = %+v, want 2 independent occurrence IDs", sel.Matches)
		}
	})

	t.Run("shared_decision_presentation_and_watch_local_interrupt_boundary", func(t *testing.T) {
		database := testdbfixture.Open(t, "watch_presentation_boundary.db")
		parentID := "parent-presentation-boundary"
		testdbseed.InsertSession(t, database, parentID, testdbseed.DefaultProjectID)
		store := NewStore(database, nil)
		ctx := t.Context()
		owner := Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parentID}
		expires := time.Now().UTC().Add(5 * time.Minute)

		genInit := bumpWatchParentGen(t, database, owner.SessionID)
		store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{
				HasWorkerCycle:      true,
				AllWorkersIdle:      false,
				ParentGeneration:    genInit,
				HasParentGeneration: true,
			}, nil
		})

		// Two explicit worker_decision_needed watches share presentation scope for the same destination.
		wDec1, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register explicit decision watch 1", err)
		wDec2, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register explicit decision watch 2", err)

		// Two all_workers_idle watches own independent watch-local level interrupts.
		wIdle1, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register idle watch 1", err)
		wIdle2, err := store.Register(ctx, RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  expires,
		})
		testutil.FailErr(t, "Register idle watch 2", err)

		// Episode 1: explicit decision opens -> exactly ONE explicit presentation across wDec1+wDec2,
		// while BOTH wIdle1 and wIdle2 independently receive their watch-local whole-set interrupt.
		genDec1 := bumpWatchParentGen(t, database, owner.SessionID)
		req1 := api.WorkerDecisionRequest{Question: "Approve migration?", Options: []string{"yes", "no"}}
		claimedDec1, err := store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-1", req1)
		testutil.FailErr(t, "RecordWorkerDecisionOpened ep1", err)
		if !claimedDec1 {
			t.Fatal("expected first explicit decision to claim presentation")
		}
		claimedInt1, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-dec-1",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-a"},
			ParentGeneration:         genDec1,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent interrupt ep1", err)
		if !claimedInt1 {
			t.Fatal("expected whole-set interrupt ep1 to record on idle watches")
		}

		selDec1, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wDec1.Handle, wDec2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark explicit decision watches ep1", err)
		if len(selDec1.Matches) != 1 || selDec1.Matches[0].Outcome != "needs_decision" {
			t.Fatalf("explicit decision matches ep1 = %+v, want exactly 1 (deduplicated across wDec1+wDec2)", selDec1.Matches)
		}
		selIdle1A, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle1.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark wIdle1 ep1", err)
		selIdle1B, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark wIdle2 ep1", err)
		if len(selIdle1A.Matches) != 1 || len(selIdle1B.Matches) != 1 {
			t.Fatalf("independent idle watches ep1 = (%d, %d), want (1, 1)", len(selIdle1A.Matches), len(selIdle1B.Matches))
		}

		// Resolution clears active interrupt signature on both idle watches.
		genBusy := bumpWatchParentGen(t, database, owner.SessionID)
		_, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      false,
			ParentGeneration:    genBusy,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent busy after ep1 resolution", err)

		// Episode 2: later distinct decision for the SAME worker handle is NOT suppressed on either layer.
		genDec2 := bumpWatchParentGen(t, database, owner.SessionID)
		req2 := api.WorkerDecisionRequest{Question: "Approve rollback?", Options: []string{"yes", "no"}}
		claimedDec2, err := store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-2", req2)
		testutil.FailErr(t, "RecordWorkerDecisionOpened ep2", err)
		if !claimedDec2 {
			t.Fatal("later distinct decision must not be suppressed on explicit decision watches")
		}
		claimedInt2, err := store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind:                     "state",
			JobID:                    "job-dec-2",
			AllWorkersIdle:           false,
			WholeSetInterruptReason:  wholeSetInterruptDecision,
			WholeSetInterruptHandles: []string{"worker-a"},
			ParentGeneration:         genDec2,
			HasParentGeneration:      true,
		})
		testutil.FailErr(t, "RecordWorkerEvent interrupt ep2", err)
		if !claimedInt2 {
			t.Fatal("later distinct decision must not be suppressed on idle watches")
		}

		selDec2, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wDec1.Handle, wDec2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark explicit decision watches ep2", err)
		if len(selDec2.Matches) != 1 || selDec2.Matches[0].OccurrenceID == selDec1.Matches[0].OccurrenceID {
			t.Fatalf("explicit decision matches ep2 = %+v, want 1 distinct match", selDec2.Matches)
		}
		selIdle2A, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle1.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark wIdle1 ep2", err)
		selIdle2B, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark wIdle2 ep2", err)
		if len(selIdle2A.Matches) != 1 || len(selIdle2B.Matches) != 1 {
			t.Fatalf("independent idle watches ep2 = (%d, %d), want (1, 1)", len(selIdle2A.Matches), len(selIdle2B.Matches))
		}
	})
}

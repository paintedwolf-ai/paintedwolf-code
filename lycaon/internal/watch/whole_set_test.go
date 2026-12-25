package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watchkind"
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
	store := NewStore(database, nil, ProjectRootAuthority(database))
	ctx := t.Context()
	expires := time.Now().UTC().Add(5 * time.Minute)

	var currentSnap WorkerWatchStateSnapshot
	var lookupErr error
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		return currentSnap, lookupErr
	})

	owner := Owner{Kind: OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-w1"}

	// Initial snapshot lookup failure must fail closed rather than fabricating idle.
	lookupErr = errors.New("worker read failed")
	_, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		ExpiresAt:  expires,
	})
	if err == nil {
		t.Fatal("expected error when coordinator state lookup fails")
	}

	// Pending decision interrupts immediately with decision_pending instead of idle.
	lookupErr = nil
	currentSnap = WorkerWatchStateSnapshot{
		HasWorkerCycle:           true,
		AllWorkersIdle:           false,
		WholeSetInterruptReason:  workeroutcomes.WaitInterruptDecision,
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
	if len(selDec.Matches) != 1 || selDec.Matches[0].SourceKind != "worker_decision_needed" || selDec.Matches[0].Outcome != string(workeroutcomes.WaitInterruptDecision) {
		t.Fatalf("unexpected decision matches: %+v", selDec.Matches)
	}

	// Actionable failed prerequisite interrupts with prerequisite_action_required instead of idle.
	currentSnap = WorkerWatchStateSnapshot{
		HasWorkerCycle:           true,
		AllWorkersIdle:           false,
		WholeSetInterruptReason:  workeroutcomes.WaitInterruptPrerequisiteAction,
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
	if len(selPre.Matches) != 1 || selPre.Matches[0].SourceKind != string(workeroutcomes.WaitInterruptPrerequisiteAction) || selPre.Matches[0].Outcome != string(workeroutcomes.WaitInterruptPrerequisiteAction) {
		t.Fatalf("unexpected prerequisite matches: %+v", selPre.Matches)
	}

	// Busy worker parks; unknown live events stay ignored until a real idle event arrives.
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
	// Neither may a reason the vocabulary does not declare, even beside an idle flag.
	for _, reason := range []workeroutcomes.WaitInterruptReason{workeroutcomes.WaitInterruptUnknown, "undeclared_reason"} {
		claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
			Kind: "state", AllWorkersIdle: true, WholeSetInterruptReason: reason,
		})
		testutil.FailErr(t, "RecordWorkerEvent "+string(reason), err)
		if claimed {
			t.Fatalf("interrupt reason %q settled all_workers_idle", reason)
		}
		if _, _, matched := initialAllWorkersIdleMatch(owner.SessionID, WorkerWatchStateSnapshot{
			HasWorkerCycle: true, AllWorkersIdle: true, WholeSetInterruptReason: reason,
		}, 0); matched {
			t.Fatalf("initial snapshot with interrupt reason %q matched", reason)
		}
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
	store := NewStore(database, nil, ProjectRootAuthority(database))
	ctx := t.Context()
	owner := Owner{Kind: OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-gen-race"}
	expires := time.Now().UTC().Add(5 * time.Minute)

	// Generation advance between snapshot read and Register commit rolls back and retries without a stale winner.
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
	if calls != 3 {
		t.Fatalf("lookup calls = %d, want 3 (initial mismatch, retry, and post-subscription replay)", calls)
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

	// Stale idle event from an earlier generation must not commit or wake the parked lease.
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

	// Non-worker watches remain unaffected by worker generation changes.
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

	// Current-generation idle event commits cleanly.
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
	store := NewStore(database, nil, ProjectRootAuthority(database))
	ctx := t.Context()
	owner := Owner{Kind: OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-busy-idle"}
	expires := time.Now().UTC().Add(5 * time.Minute)

	gen1 := bumpWatchParentGen(t, database, owner.SessionID)
	calls := 0
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		calls++
		if calls == 1 {
			// Last worker finishes and advances generation before Register commits.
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
	store := NewStore(database, nil, ProjectRootAuthority(database))
	ctx := t.Context()
	owner := Owner{Kind: OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-delayed-rearm"}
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

	// Delayed busy event from an earlier generation must not rearm the cursor.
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

	// Delayed decision interrupt from an earlier generation must not rearm or emit a match.
	claimed, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                     "state",
		JobID:                    "job-old-ask",
		AllWorkersIdle:           false,
		WholeSetInterruptReason:  workeroutcomes.WaitInterruptDecision,
		WholeSetInterruptHandles: []string{"old-worker"},
		ParentGeneration:         gen1,
		HasParentGeneration:      true,
	})
	testutil.FailErr(t, "RecordWorkerEvent delayed interrupt", err)
	if claimed {
		t.Fatal("delayed interrupt at stale generation must not commit or rearm")
	}

	// Repeated idle at the same generation stays suppressed while the cursor remains disarmed.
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

func TestWorkerRecoveryPreservesIndependentFacts(t *testing.T) {
	snap := WorkerWatchStateSnapshot{
		HasWorkerCycle:          true,
		AllWorkersIdle:          true,
		WholeSetInterruptReason: workeroutcomes.WaitInterruptUnknown,
		CompletedScans:          []ScanDoneFact{{ScanID: "done", Status: "complete"}},
	}
	for _, repeat := range []bool{false, true} {
		req := RegisterRequest{
			Repeat:     repeat,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}, {Kind: "scan_done"}},
		}
		matches, cursors := coordinatorSnapshotMatches(req, snap, false)
		if len(matches) != 1 || matches[0].OccurrenceID != "scan_done:done" || len(cursors) != 0 {
			t.Fatalf("repeat=%v, matches=%+v, cursors=%v", repeat, matches, cursors)
		}
	}
}

// While a worker's end is stored for the first condition, another event says
// that the state of the second no longer holds. The end must then report the
// state again.
func TestAWorkerStateIsJudgedOnTheWatchAsItIsStored(t *testing.T) {
	for _, kind := range []string{awaitstore.AllWorkersIdle, awaitstore.OverlayPromotePending} {
		t.Run(kind, func(t *testing.T) {
			database := testdbfixture.Open(t, "watch_state_as_stored.db")
			testdbseed.InsertSession(t, database, "parent-state", testdbseed.DefaultProjectID)
			owner := Owner{Kind: OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-state"}
			var between func()
			roots := ProjectRootAuthority(database)
			store := NewStore(database, nil, func(ctx context.Context, reg Registration) (bool, AuthorityReason, error) {
				if run := between; run != nil {
					between = nil
					run()
				}
				return roots(ctx, reg)
			})
			reg, err := store.Register(t.Context(), RegisterRequest{
				Owner:      owner,
				Conditions: []awaitstore.Condition{{Kind: "next_worker_done"}, {Kind: kind}},
				Repeat:     true,
				ExpiresAt:  time.Now().UTC().Add(5 * time.Minute),
			})
			testutil.FailErr(t, "register", err)
			event := func(job string, holds bool) WorkerWatchEvent {
				ev := WorkerWatchEvent{Kind: watchkind.WorkerEventState, AllWorkersIdle: holds, OverlayPromotePending: holds}
				if job != "" {
					ev.Kind, ev.JobID, ev.Outcome = watchkind.WorkerEventTerminal, job, string(awaitstore.OutcomeSatisfied)
				}
				return ev
			}
			record := func(ev WorkerWatchEvent) {
				t.Helper()
				_, err := store.RecordWorkerEvent(t.Context(), owner.SessionID, ev)
				testutil.FailErr(t, "record event", err)
			}
			record(event("first", true))
			between = func() { record(event("", false)) }
			record(event("second", true))
			if between != nil {
				t.Fatal("the second end was stored without an authority check")
			}

			selected, err := store.SelectOrPark(t.Context(), SelectRequest{Owner: owner, Handles: []string{reg.Handle}})
			testutil.FailErr(t, "select", err)
			reported := 0
			for _, match := range selected.Matches {
				if match.SourceKind == kind {
					reported++
				}
			}
			if reported != 2 {
				t.Fatalf("%s was reported %d times, want once for each time it became true: %+v", kind, reported, selected.Matches)
			}
		})
	}
}

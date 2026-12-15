package watch

import (
	"context"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newWholeSetReplayFixture(t *testing.T, name string) (*db.Store, *Store, Owner, time.Time) {
	t.Helper()
	database := testdbfixture.Open(t, name+".db")
	parentID := "parent-" + name
	testdbseed.InsertSession(t, database, parentID, testdbseed.DefaultProjectID)
	return database, NewStore(database, nil), Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parentID}, time.Now().UTC().Add(5 * time.Minute)
}

func setSnapshotSequence(store *Store, steps ...func() WorkerWatchStateSnapshot) {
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

func TestWholeSetReplayMixedAlternatives(t *testing.T) {
	mixedConds := []awaitstore.Condition{
		{Kind: "all_workers_idle"},
		{Kind: "overlay_promote_pending"},
		{Kind: "scan_done"},
	}

	t.Run("one_shot_prerequisite_interrupt", func(t *testing.T) {
		database, store, owner, expires := newWholeSetReplayFixture(t, "replay_oneshot")
		ctx := t.Context()
		genInitial := bumpWatchParentGen(t, database, owner.SessionID)
		setSnapshotSequence(store,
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
		database, store, owner, expires := newWholeSetReplayFixture(t, "replay_stale")
		ctx := t.Context()
		genObserved := bumpWatchParentGen(t, database, owner.SessionID)
		setSnapshotSequence(store,
			func() WorkerWatchStateSnapshot {
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:      true,
					AllWorkersIdle:      false,
					ParentGeneration:    genObserved,
					HasParentGeneration: true,
				}
			},
			func() WorkerWatchStateSnapshot {
				// Advance the durable generation before returning the earlier idle snapshot.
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
		database, store, owner, expires := newWholeSetReplayFixture(t, "replay_repeat")
		ctx := t.Context()
		genIdle1 := bumpWatchParentGen(t, database, owner.SessionID)
		var genDecision int64
		setSnapshotSequence(store,
			func() WorkerWatchStateSnapshot {
				return WorkerWatchStateSnapshot{
					HasWorkerCycle:        true,
					AllWorkersIdle:        true,
					OverlayPromotePending: true,
					CompletedScans:        []ScanDoneFact{{ScanID: "scan-1", Status: "completed"}},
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
					CompletedScans:           []ScanDoneFact{{ScanID: "scan-1", Status: "completed"}},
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
	t.Run("dedupes_unchanged_interrupt_and_rearms_fresh_same_handle_episode", func(t *testing.T) {
		database, store, owner, expires := newWholeSetReplayFixture(t, "interrupt_identity")
		ctx := t.Context()

		genOpen1 := bumpWatchParentGen(t, database, owner.SessionID)
		// Initial registration and post-subscription replay observe the same pending decision without JobID.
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
			t.Fatalf("first decision matches = %+v, want single %q", sel1.Matches, wholeSetInterruptDecision)
		}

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
		database, store, owner, expires := newWholeSetReplayFixture(t, "interrupt_alts")
		ctx := t.Context()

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
}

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
	"github.com/lycaon/lycaon/pkg/api"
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

func TestWholeSetPresentationScopeBoundary(t *testing.T) {
	database, store, owner, expires := newWholeSetReplayFixture(t, "presentation_boundary")
	ctx := t.Context()

	genInit := bumpWatchParentGen(t, database, owner.SessionID)
	store.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
		return WorkerWatchStateSnapshot{
			HasWorkerCycle:      true,
			AllWorkersIdle:      false,
			ParentGeneration:    genInit,
			HasParentGeneration: true,
		}, nil
	})

	// Explicit decision watches share destination presentation scope; idle watches own local level interrupts.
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

	genDec1 := bumpWatchParentGen(t, database, owner.SessionID)
	req1 := api.WorkerDecisionRequest{Question: "Approve migration?", Options: []string{"yes", "no"}}
	claimedDec1, err := store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-1", req1)
	testutil.FailErr(t, "RecordWorkerDecisionOpened ep1", err)
	if !claimedDec1 {
		t.Fatal("expected first explicit decision to claim presentation")
	}

	// Collect and commit the actual delivery batch; this exhausts queued matches and admits the shared presentation claim.
	batch1, ok, err := ReserveCollectBatch(ctx, store, owner, "req-dec-1")
	testutil.FailErr(t, "ReserveCollectBatch ep1", err)
	if !ok || len(batch1.Matches) == 0 {
		t.Fatalf("ReserveCollectBatch ep1 = (ok=%v, matches=%+v), want delivered decision", ok, batch1.Matches)
	}
	testutil.FailErr(t, "CommitCollectBatch ep1", CommitCollectBatch(ctx, store, owner.SessionID, batch1.DeliveryID))

	// Both explicit watches are exhausted after commit, and re-delivering the same decision hits AlreadyAdmitted with zero pending duplicates.
	selDec1Again, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wDec1.Handle, wDec2.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark explicit decision watches ep1 exhaustion", err)
	if len(selDec1Again.Matches) != 0 {
		t.Fatalf("explicit decision watches after commit = %+v, want 0 pending duplicates", selDec1Again.Matches)
	}
	_, err = store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-1", req1)
	testutil.FailErr(t, "RecordWorkerDecisionOpened ep1 duplicate after admit", err)
	selDec1Dup, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wDec1.Handle, wDec2.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark explicit decision watches after admitted duplicate", err)
	if len(selDec1Dup.Matches) != 0 {
		t.Fatalf("admitted decision re-appeared as pending = %+v, want 0", selDec1Dup.Matches)
	}

	// Level interrupts wake both idle watches independently without emitting a second explicit decision notification.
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
	selDecAfterLevel, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wDec1.Handle, wDec2.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark explicit decision watches after level interrupt", err)
	if len(selDecAfterLevel.Matches) != 0 {
		t.Fatalf("level interrupt leaked onto explicit decision watches: %+v", selDecAfterLevel.Matches)
	}
	selIdle1A, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle1.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark wIdle1 ep1", err)
	selIdle1B, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle2.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark wIdle2 ep1", err)
	if len(selIdle1A.Matches) != 1 || len(selIdle1B.Matches) != 1 {
		t.Fatalf("independent idle watches ep1 = (%d, %d), want (1, 1)", len(selIdle1A.Matches), len(selIdle1B.Matches))
	}

	genBusy := bumpWatchParentGen(t, database, owner.SessionID)
	_, err = store.RecordWorkerEvent(ctx, owner.SessionID, WorkerWatchEvent{
		Kind:                "state",
		AllWorkersIdle:      false,
		ParentGeneration:    genBusy,
		HasParentGeneration: true,
	})
	testutil.FailErr(t, "RecordWorkerEvent busy after ep1 resolution", err)

	// A later distinct decision for the same handle is neither suppressed on explicit watches nor on idle watches.
	genDec2 := bumpWatchParentGen(t, database, owner.SessionID)
	req2 := api.WorkerDecisionRequest{Question: "Approve rollback?", Options: []string{"yes", "no"}}
	claimedDec2, err := store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-2", req2)
	testutil.FailErr(t, "RecordWorkerDecisionOpened ep2", err)
	if !claimedDec2 {
		t.Fatal("later distinct decision must not be suppressed on explicit decision watches")
	}
	batch2, ok, err := ReserveCollectBatch(ctx, store, owner, "req-dec-2")
	testutil.FailErr(t, "ReserveCollectBatch ep2", err)
	if !ok || len(batch2.Matches) == 0 || batch2.Matches[0].OccurrenceID == batch1.Matches[0].OccurrenceID {
		t.Fatalf("ReserveCollectBatch ep2 = (ok=%v, matches=%+v), want distinct delivered decision", ok, batch2.Matches)
	}
	testutil.FailErr(t, "CommitCollectBatch ep2", CommitCollectBatch(ctx, store, owner.SessionID, batch2.DeliveryID))
	selDec2Again, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wDec1.Handle, wDec2.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark explicit decision watches ep2 exhaustion", err)
	if len(selDec2Again.Matches) != 0 {
		t.Fatalf("explicit decision watches after ep2 commit = %+v, want 0 pending duplicates", selDec2Again.Matches)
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
	selIdle2A, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle1.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark wIdle1 ep2", err)
	selIdle2B, err := store.SelectOrPark(ctx, SelectRequest{Owner: owner, Handles: []string{wIdle2.Handle}, AllowPark: false})
	testutil.FailErr(t, "SelectOrPark wIdle2 ep2", err)
	if len(selIdle2A.Matches) != 1 || len(selIdle2B.Matches) != 1 {
		t.Fatalf("independent idle watches ep2 = (%d, %d), want (1, 1)", len(selIdle2A.Matches), len(selIdle2B.Matches))
	}
}

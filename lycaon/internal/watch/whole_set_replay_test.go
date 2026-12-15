package watch

import (
	"context"
	"errors"
	"strings"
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
	wantOcc1 := DecisionOccurrenceID("job-dec-1", req1)
	claimedDec1, err := store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-1", req1)
	testutil.FailErr(t, "RecordWorkerDecisionOpened ep1", err)
	if !claimedDec1 {
		t.Fatal("expected first explicit decision to claim presentation")
	}

	batch1, ok, err := ReserveCollectBatch(ctx, store, owner, "req-dec-1")
	testutil.FailErr(t, "ReserveCollectBatch ep1", err)
	if !ok || len(batch1.Matches) != 2 {
		t.Fatalf("ReserveCollectBatch ep1 = (ok=%v, matches=%d), want 2 reserved watch matches", ok, len(batch1.Matches))
	}
	for _, m := range batch1.Matches {
		if !m.SharedPresentation || m.SourceKind != "worker_decision_needed" || m.Outcome != "needs_decision" || m.OccurrenceID != wantOcc1 {
			t.Fatalf("unexpected reserved match in ep1: %+v", m)
		}
	}
	presented1 := PresentedMatches(batch1)
	if len(presented1) != 1 || presented1[0].OccurrenceID != wantOcc1 || presented1[0].Outcome != "needs_decision" {
		t.Fatalf("PresentedMatches ep1 = %+v, want single presentation for %q", presented1, wantOcc1)
	}
	// Release restores both watches before commit; re-reserve and commit exhausts both watches.
	testutil.FailErr(t, "ReleaseCollectBatch ep1", ReleaseCollectBatch(ctx, store, owner.SessionID, batch1.DeliveryID))
	batch1, ok, err = ReserveCollectBatch(ctx, store, owner, "req-dec-1-retry")
	testutil.FailErr(t, "ReserveCollectBatch ep1 retry", err)
	if !ok || len(batch1.Matches) != 2 || len(PresentedMatches(batch1)) != 1 {
		t.Fatalf("ReserveCollectBatch ep1 retry = (ok=%v, reserved=%d, presented=%d), want (true, 2, 1)", ok, len(batch1.Matches), len(PresentedMatches(batch1)))
	}
	testutil.FailErr(t, "CommitCollectBatch ep1", CommitCollectBatch(ctx, store, owner.SessionID, batch1.DeliveryID))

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

	genDec2 := bumpWatchParentGen(t, database, owner.SessionID)
	req2 := api.WorkerDecisionRequest{Question: "Approve rollback?", Options: []string{"yes", "no"}}
	wantOcc2 := DecisionOccurrenceID("job-dec-2", req2)
	claimedDec2, err := store.RecordWorkerDecisionOpened(ctx, owner.SessionID, "worker-a", "job-dec-2", req2)
	testutil.FailErr(t, "RecordWorkerDecisionOpened ep2", err)
	if !claimedDec2 {
		t.Fatal("later distinct decision must not be suppressed on explicit decision watches")
	}
	batch2, ok, err := ReserveCollectBatch(ctx, store, owner, "req-dec-2")
	testutil.FailErr(t, "ReserveCollectBatch ep2", err)
	if !ok || len(batch2.Matches) != 2 {
		t.Fatalf("ReserveCollectBatch ep2 = (ok=%v, matches=%d), want 2 reserved watch matches", ok, len(batch2.Matches))
	}
	presented2 := PresentedMatches(batch2)
	if len(presented2) != 1 ||
		presented2[0].SourceKind != "worker_decision_needed" ||
		presented2[0].Outcome != "needs_decision" ||
		presented2[0].OccurrenceID != wantOcc2 ||
		presented2[0].OccurrenceID == wantOcc1 {
		t.Fatalf("PresentedMatches ep2 = %+v, want single distinct match for %q", presented2, wantOcc2)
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

	t.Run("wake_commit_shared_decision_and_independent_idle_episodes", func(t *testing.T) {
		wDB, wStore, wOwner, wExp := newWholeSetReplayFixture(t, "wake_presentation")
		wCtx := t.Context()
		gen0 := bumpWatchParentGen(t, wDB, wOwner.SessionID)
		wStore.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{HasWorkerCycle: true, AllWorkersIdle: false, ParentGeneration: gen0, HasParentGeneration: true}, nil
		})
		for range 2 {
			_, err := wStore.Register(wCtx, RegisterRequest{
				Owner:      wOwner,
				Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
				Delivery:   DeliveryWake,
				Repeat:     true,
				ExpiresAt:  wExp,
			})
			testutil.FailErr(t, "Register wake decision watch", err)
			_, err = wStore.Register(wCtx, RegisterRequest{
				Owner:      wOwner,
				Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
				Delivery:   DeliveryWake,
				Repeat:     true,
				ExpiresAt:  wExp,
			})
			testutil.FailErr(t, "Register wake idle watch", err)
		}

		// Two wake decision watches reserve both rows, commit cleanly through the strict count guard, and present once.
		reqA := api.WorkerDecisionRequest{Question: "Approve wake deploy?", Options: []string{"yes", "no"}}
		occA := DecisionOccurrenceID("job-wake-1", reqA)
		_, err := wStore.RecordWorkerDecisionOpened(wCtx, wOwner.SessionID, "worker-w", "job-wake-1", reqA)
		testutil.FailErr(t, "RecordWorkerDecisionOpened wake", err)
		wBatch, _, ok, err := prepareAmbientWakeBatch(wCtx, wStore, wOwner.SessionID, time.Now().UTC())
		testutil.FailErr(t, "prepareAmbientWakeBatch decision", err)
		if !ok || len(wBatch.Matches) != 2 || len(PresentedMatches(wBatch)) != 1 || PresentedMatches(wBatch)[0].OccurrenceID != occA {
			t.Fatalf("wake decision batch = (ok=%v, reserved=%d, presented=%+v), want (true, 2, 1 for %q)", ok, len(wBatch.Matches), PresentedMatches(wBatch), occA)
		}
		// Authority revocation between reserve and commit withdraws the wake cleanly.
		wStore.SetAuthorityChecker(func(context.Context, Registration) (bool, string, error) { return false, "revoked", nil })
		txRev, err := wDB.BeginTx(wCtx, nil)
		testutil.FailErr(t, "BeginTx revoked wake", err)
		_, err = commitAmbientWakeTx(wCtx, wStore, txRev, wOwner.SessionID, wBatch)
		_ = txRev.Rollback()
		if !errors.Is(err, errWakeWithdrawn) {
			t.Fatalf("commitAmbientWakeTx under revoked authority = %v, want errWakeWithdrawn", err)
		}
		wStore.SetAuthorityChecker(nil)

		txOK, err := wDB.BeginTx(wCtx, nil)
		testutil.FailErr(t, "BeginTx commit wake decision", err)
		_, err = commitAmbientWakeTx(wCtx, wStore, txOK, wOwner.SessionID, wBatch)
		testutil.FailErr(t, "commitAmbientWakeTx decision", err)
		testutil.FailErr(t, "Commit wake decision", txOK.Commit())

		// Two independent all_workers_idle watches with identical local occurrence IDs both reserve, present, and commit.
		genIdle := bumpWatchParentGen(t, wDB, wOwner.SessionID)
		_, err = wStore.RecordWorkerEvent(wCtx, wOwner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent wake idle", err)
		idleBatch, _, ok, err := prepareAmbientWakeBatch(wCtx, wStore, wOwner.SessionID, time.Now().UTC())
		testutil.FailErr(t, "prepareAmbientWakeBatch idle", err)
		if !ok || len(idleBatch.Matches) != 2 || len(PresentedMatches(idleBatch)) != 2 {
			t.Fatalf("wake idle batch = (ok=%v, reserved=%d, presented=%d), want (true, 2, 2)", ok, len(idleBatch.Matches), len(PresentedMatches(idleBatch)))
		}
		txIdle, err := wDB.BeginTx(wCtx, nil)
		testutil.FailErr(t, "BeginTx commit wake idle", err)
		_, err = commitAmbientWakeTx(wCtx, wStore, txIdle, wOwner.SessionID, idleBatch)
		testutil.FailErr(t, "commitAmbientWakeTx idle", err)
		testutil.FailErr(t, "Commit wake idle", txIdle.Commit())
	})

	t.Run("bounded_batch_defers_duplicate_and_retires_after_admission", func(t *testing.T) {
		bDB, bStore, bOwner, bExp := newWholeSetReplayFixture(t, "bounded_duplicate")
		bCtx := t.Context()
		gen0 := bumpWatchParentGen(t, bDB, bOwner.SessionID)
		bStore.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{HasWorkerCycle: true, AllWorkersIdle: false, ParentGeneration: gen0, HasParentGeneration: true}, nil
		})
		for range 2 {
			_, err := bStore.Register(bCtx, RegisterRequest{
				Owner:      bOwner,
				Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
				Repeat:     true,
				ExpiresAt:  bExp,
			})
			testutil.FailErr(t, "Register bounded decision watch", err)
		}

		// Oversized payload forces the second watch's duplicate match past MaxBatchBytes into the next batch.
		bigReq := api.WorkerDecisionRequest{Question: strings.Repeat("q", MaxBatchBytes), Options: []string{"yes", "no"}}
		_, err := bStore.RecordWorkerDecisionOpened(bCtx, bOwner.SessionID, "worker-b", "job-bounded-1", bigReq)
		testutil.FailErr(t, "RecordWorkerDecisionOpened bounded", err)
		first, ok, err := ReserveCollectBatch(bCtx, bStore, bOwner, "req-bounded-1")
		testutil.FailErr(t, "ReserveCollectBatch bounded first", err)
		if !ok || len(first.Matches) != 1 {
			t.Fatalf("bounded first batch = (ok=%v, len=%d), want (true, 1)", ok, len(first.Matches))
		}
		testutil.FailErr(t, "CommitCollectBatch bounded first", CommitCollectBatch(bCtx, bStore, bOwner.SessionID, first.DeliveryID))

		// Second batch sees the deferred duplicate, retires it without presenting, and leaves zero pending matches.
		second, ok, err := ReserveCollectBatch(bCtx, bStore, bOwner, "req-bounded-2")
		testutil.FailErr(t, "ReserveCollectBatch bounded second", err)
		if ok || len(second.Matches) != 0 {
			t.Fatalf("deferred admitted duplicate presented = (ok=%v, matches=%+v), want (false, 0)", ok, second.Matches)
		}
		// A distinct later decision still delivers cleanly.
		nextReq := api.WorkerDecisionRequest{Question: "Next decision?", Options: []string{"ok"}}
		_, err = bStore.RecordWorkerDecisionOpened(bCtx, bOwner.SessionID, "worker-b", "job-bounded-2", nextReq)
		testutil.FailErr(t, "RecordWorkerDecisionOpened bounded next", err)
		third, ok, err := ReserveCollectBatch(bCtx, bStore, bOwner, "req-bounded-3")
		testutil.FailErr(t, "ReserveCollectBatch bounded third", err)
		if !ok || len(PresentedMatches(third)) != 1 {
			t.Fatalf("distinct later decision after bounded retirement = (ok=%v, presented=%d), want (true, 1)", ok, len(PresentedMatches(third)))
		}
	})

	t.Run("independent_same_id_episodes_survive_separate_committed_batches_and_release_retry", func(t *testing.T) {
		iDB, iStore, iOwner, iExp := newWholeSetReplayFixture(t, "separate_local_episodes")
		iCtx := t.Context()
		gen1 := bumpWatchParentGen(t, iDB, iOwner.SessionID)
		iStore.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{HasWorkerCycle: true, AllWorkersIdle: true, ParentGeneration: gen1, HasParentGeneration: true}, nil
		})

		// Watch A emits all_workers_idle:0:ep1, releases once, retries, and commits.
		_, err := iStore.Register(iCtx, RegisterRequest{
			Owner:      iOwner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			ExpiresAt:  iExp,
		})
		testutil.FailErr(t, "Register watch A", err)
		batchA, ok, err := ReserveCollectBatch(iCtx, iStore, iOwner, "req-local-a-1")
		testutil.FailErr(t, "ReserveCollectBatch watch A", err)
		if !ok || len(batchA.Matches) != 1 || batchA.Matches[0].SharedPresentation {
			t.Fatalf("watch A first batch = (ok=%v, matches=%+v), want 1 non-shared match", ok, batchA.Matches)
		}
		testutil.FailErr(t, "ReleaseCollectBatch watch A", ReleaseCollectBatch(iCtx, iStore, iOwner.SessionID, batchA.DeliveryID))
		batchA, ok, err = ReserveCollectBatch(iCtx, iStore, iOwner, "req-local-a-2")
		testutil.FailErr(t, "ReserveCollectBatch watch A retry", err)
		if !ok || len(batchA.Matches) != 1 || batchA.Matches[0].SharedPresentation {
			t.Fatalf("watch A retry batch = (ok=%v, matches=%+v), want 1 non-shared match", ok, batchA.Matches)
		}
		testutil.FailErr(t, "CommitCollectBatch watch A", CommitCollectBatch(iCtx, iStore, iOwner.SessionID, batchA.DeliveryID))

		// Watch B registers later and emits its own all_workers_idle:0:ep1; committing A must not retire B.
		_, err = iStore.Register(iCtx, RegisterRequest{
			Owner:      iOwner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			ExpiresAt:  iExp,
		})
		testutil.FailErr(t, "Register watch B", err)
		batchB, ok, err := ReserveCollectBatch(iCtx, iStore, iOwner, "req-local-b")
		testutil.FailErr(t, "ReserveCollectBatch watch B", err)
		if !ok || len(batchB.Matches) != 1 || batchB.Matches[0].OccurrenceID != batchA.Matches[0].OccurrenceID || batchB.Matches[0].SharedPresentation {
			t.Fatalf("watch B batch = (ok=%v, matches=%+v), want independent match %q", ok, batchB.Matches, batchA.Matches[0].OccurrenceID)
		}
		testutil.FailErr(t, "CommitCollectBatch watch B", CommitCollectBatch(iCtx, iStore, iOwner.SessionID, batchB.DeliveryID))
	})

	t.Run("opaque_arbitrary_occurrence_ids_follow_producer_intent", func(t *testing.T) {
		oDB, oStore, oOwner, oExp := newWholeSetReplayFixture(t, "opaque_producer_intent")
		oCtx := t.Context()
		_ = bumpWatchParentGen(t, oDB, oOwner.SessionID)

		wA, err := oStore.Register(oCtx, RegisterRequest{
			Owner:      oOwner,
			Conditions: []awaitstore.Condition{{Kind: "scan_done"}},
			Repeat:     true,
			ExpiresAt:  oExp,
		})
		testutil.FailErr(t, "Register opaque watch A", err)
		wB, err := oStore.Register(oCtx, RegisterRequest{
			Owner:      oOwner,
			Conditions: []awaitstore.Condition{{Kind: "scan_done"}},
			Repeat:     true,
			ExpiresAt:  oExp,
		})
		testutil.FailErr(t, "Register opaque watch B", err)

		// Unclaimed arbitrary ID stays independent across separate committed batches.
		_, ok, err := oStore.RecordMatch(oCtx, wA.WatchID, MatchInput{
			SourceKind:   "scan_done",
			OccurrenceID: "opaque-local-alpha",
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "scan_done"},
		}, nil)
		testutil.FailErr(t, "RecordMatch opaque local A", err)
		if !ok {
			t.Fatal("expected unclaimed match on watch A")
		}
		batchLocalA, ok, err := ReserveCollectBatch(oCtx, oStore, oOwner, "req-opaque-local-a")
		testutil.FailErr(t, "ReserveCollectBatch opaque local A", err)
		if !ok || len(batchLocalA.Matches) != 1 || batchLocalA.Matches[0].SharedPresentation {
			t.Fatalf("opaque local A = (ok=%v, matches=%+v), want 1 non-shared match", ok, batchLocalA.Matches)
		}
		testutil.FailErr(t, "CommitCollectBatch opaque local A", CommitCollectBatch(oCtx, oStore, oOwner.SessionID, batchLocalA.DeliveryID))

		_, ok, err = oStore.RecordMatch(oCtx, wB.WatchID, MatchInput{
			SourceKind:   "scan_done",
			OccurrenceID: "opaque-local-alpha",
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "scan_done"},
		}, nil)
		testutil.FailErr(t, "RecordMatch opaque local B", err)
		if !ok {
			t.Fatal("expected unclaimed match on watch B")
		}
		batchLocalB, ok, err := ReserveCollectBatch(oCtx, oStore, oOwner, "req-opaque-local-b")
		testutil.FailErr(t, "ReserveCollectBatch opaque local B", err)
		if !ok || len(batchLocalB.Matches) != 1 || batchLocalB.Matches[0].SharedPresentation {
			t.Fatalf("opaque local B = (ok=%v, matches=%+v), want 1 independent non-shared match", ok, batchLocalB.Matches)
		}
		testutil.FailErr(t, "CommitCollectBatch opaque local B", CommitCollectBatch(oCtx, oStore, oOwner.SessionID, batchLocalB.DeliveryID))

		// Producer-claimed arbitrary ID deduplicates presentation without depending on spelling.
		sharedInput := MatchInput{
			SourceKind:   "scan_done",
			OccurrenceID: "opaque-shared-beta",
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "scan_done"},
		}
		_, ok, err = recordObservation(oCtx, oStore, wA.WatchID, sharedInput, nil, &PresentationDecision{})
		testutil.FailErr(t, "recordObservation opaque shared A", err)
		if !ok {
			t.Fatal("expected producer-claimed match on watch A")
		}
		_, ok, err = recordObservation(oCtx, oStore, wB.WatchID, sharedInput, nil, &PresentationDecision{})
		testutil.FailErr(t, "recordObservation opaque shared B", err)
		if !ok {
			t.Fatal("expected producer-claimed match on watch B")
		}
		batchShared, ok, err := ReserveCollectBatch(oCtx, oStore, oOwner, "req-opaque-shared")
		testutil.FailErr(t, "ReserveCollectBatch opaque shared", err)
		if !ok || len(batchShared.Matches) != 2 || len(PresentedMatches(batchShared)) != 1 || !PresentedMatches(batchShared)[0].SharedPresentation {
			t.Fatalf("opaque shared = (ok=%v, reserved=%d, presented=%+v), want (true, 2, 1 shared)", ok, len(batchShared.Matches), PresentedMatches(batchShared))
		}
		testutil.FailErr(t, "CommitCollectBatch opaque shared", CommitCollectBatch(oCtx, oStore, oOwner.SessionID, batchShared.DeliveryID))
	})

	t.Run("explicit_selection_across_two_watches_admits_shared_decision_and_keeps_local_independent", func(t *testing.T) {
		sDB, sStore, sOwner, sExp := newWholeSetReplayFixture(t, "select_across_two")
		sCtx := t.Context()
		gen0 := bumpWatchParentGen(t, sDB, sOwner.SessionID)
		sStore.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{HasWorkerCycle: true, AllWorkersIdle: false, ParentGeneration: gen0, HasParentGeneration: true}, nil
		})

		sDec1, err := sStore.Register(sCtx, RegisterRequest{
			Owner:      sOwner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  sExp,
		})
		testutil.FailErr(t, "Register select decision watch 1", err)
		sDec2, err := sStore.Register(sCtx, RegisterRequest{
			Owner:      sOwner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  sExp,
		})
		testutil.FailErr(t, "Register select decision watch 2", err)
		sIdle1, err := sStore.Register(sCtx, RegisterRequest{
			Owner:      sOwner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  sExp,
		})
		testutil.FailErr(t, "Register select idle watch 1", err)
		sIdle2, err := sStore.Register(sCtx, RegisterRequest{
			Owner:      sOwner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  sExp,
		})
		testutil.FailErr(t, "Register select idle watch 2", err)

		// Selecting sDec1 admits the shared decision so a subsequent selection on sDec2 retires the duplicate with zero matches.
		req1 := api.WorkerDecisionRequest{Question: "Approve select deploy?", Options: []string{"yes", "no"}}
		occ1 := DecisionOccurrenceID("job-sel-1", req1)
		_, err = sStore.RecordWorkerDecisionOpened(sCtx, sOwner.SessionID, "worker-s", "job-sel-1", req1)
		testutil.FailErr(t, "RecordWorkerDecisionOpened select ep1", err)
		sel1, err := sStore.SelectOrPark(sCtx, SelectRequest{Owner: sOwner, Handles: []string{sDec1.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark sDec1 ep1", err)
		if len(sel1.Matches) != 1 || sel1.Matches[0].OccurrenceID != occ1 || !sel1.Matches[0].SharedPresentation {
			t.Fatalf("SelectOrPark sDec1 ep1 = %+v, want single shared match %q", sel1.Matches, occ1)
		}
		sel2, err := sStore.SelectOrPark(sCtx, SelectRequest{Owner: sOwner, Handles: []string{sDec2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark sDec2 ep1", err)
		if len(sel2.Matches) != 0 {
			t.Fatalf("SelectOrPark sDec2 ep1 after sDec1 admitted = %+v, want 0 duplicate matches", sel2.Matches)
		}

		// Selecting sIdle1 does not suppress sIdle2 for watch-local all_workers_idle.
		genIdle := bumpWatchParentGen(t, sDB, sOwner.SessionID)
		_, err = sStore.RecordWorkerEvent(sCtx, sOwner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent select idle", err)
		selIdleA, err := sStore.SelectOrPark(sCtx, SelectRequest{Owner: sOwner, Handles: []string{sIdle1.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark sIdle1", err)
		selIdleB, err := sStore.SelectOrPark(sCtx, SelectRequest{Owner: sOwner, Handles: []string{sIdle2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark sIdle2", err)
		if len(selIdleA.Matches) != 1 || len(selIdleB.Matches) != 1 {
			t.Fatalf("SelectOrPark independent idle watches = (%d, %d), want (1, 1)", len(selIdleA.Matches), len(selIdleB.Matches))
		}

		// A later distinct decision delivers cleanly on sDec2.
		req2 := api.WorkerDecisionRequest{Question: "Approve select rollback?", Options: []string{"yes", "no"}}
		occ2 := DecisionOccurrenceID("job-sel-2", req2)
		_, err = sStore.RecordWorkerDecisionOpened(sCtx, sOwner.SessionID, "worker-s", "job-sel-2", req2)
		testutil.FailErr(t, "RecordWorkerDecisionOpened select ep2", err)
		selNext, err := sStore.SelectOrPark(sCtx, SelectRequest{Owner: sOwner, Handles: []string{sDec2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark sDec2 ep2", err)
		if len(selNext.Matches) != 1 || selNext.Matches[0].OccurrenceID != occ2 {
			t.Fatalf("SelectOrPark sDec2 ep2 = %+v, want single match %q", selNext.Matches, occ2)
		}
	})
}

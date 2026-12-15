package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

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
		revBatch := wBatch
		revBatch.Matches = append([]RecordedMatch(nil), wBatch.Matches...)
		_, err = commitAmbientWakeTx(wCtx, wStore, txRev, wOwner.SessionID, revBatch)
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
		const watchCount = 3
		for range watchCount {
			_, err := bStore.Register(bCtx, RegisterRequest{
				Owner:      bOwner,
				Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
				Repeat:     true,
				ExpiresAt:  bExp,
			})
			testutil.FailErr(t, "Register bounded decision watch", err)
		}

		// Three watches with inline ~1.6 KiB evidence (below MaxInlineMatchBytes) exceed MaxBatchBytes (4 KiB), deferring the third duplicate.
		bigReq := api.WorkerDecisionRequest{Question: strings.Repeat("q", 1500), Options: []string{"yes", "no"}}
		_, err := bStore.RecordWorkerDecisionOpened(bCtx, bOwner.SessionID, "worker-b", "job-bounded-1", bigReq)
		testutil.FailErr(t, "RecordWorkerDecisionOpened bounded", err)
		first, ok, err := ReserveCollectBatch(bCtx, bStore, bOwner, "req-bounded-1")
		testutil.FailErr(t, "ReserveCollectBatch bounded first", err)
		if !ok || len(first.Matches) == 0 || len(first.Matches) >= watchCount || len(PresentedMatches(first)) != 1 {
			t.Fatalf("bounded first batch = (ok=%v, reserved=%d, presented=%d), want partial batch (<%d) with 1 presentation", ok, len(first.Matches), len(PresentedMatches(first)), watchCount)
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
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  oExp,
		})
		testutil.FailErr(t, "Register opaque watch A", err)
		wB, err := oStore.Register(oCtx, RegisterRequest{
			Owner:      oOwner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  oExp,
		})
		testutil.FailErr(t, "Register opaque watch B", err)

		// Unclaimed arbitrary ID stays independent across separate committed batches.
		_, ok, err := oStore.RecordMatch(oCtx, wA.WatchID, MatchInput{
			SourceKind:   "worker_decision_needed",
			OccurrenceID: "opaque-local-alpha",
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "worker_decision_needed"},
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
			SourceKind:   "worker_decision_needed",
			OccurrenceID: "opaque-local-alpha",
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "worker_decision_needed"},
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
			SourceKind:   "worker_decision_needed",
			OccurrenceID: "opaque-shared-beta",
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "worker_decision_needed"},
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

	t.Run("simultaneous_two_handle_selection_immediate_and_parked", func(t *testing.T) {
		mDB, mStore, mOwner, mExp := newWholeSetReplayFixture(t, "select_simultaneous")
		var nextReceipt atomic.Int64
		mStore.SetMatchReceiptMint(func(_ context.Context, _ *sql.Tx, _, _, _ string) (string, error) {
			return fmt.Sprintf("watch_match#%d", nextReceipt.Add(1)), nil
		})
		mCtx := t.Context()
		gen0 := bumpWatchParentGen(t, mDB, mOwner.SessionID)
		mStore.SetCoordinatorStateLookup(func(context.Context, string) (WorkerWatchStateSnapshot, error) {
			return WorkerWatchStateSnapshot{HasWorkerCycle: true, AllWorkersIdle: false, ParentGeneration: gen0, HasParentGeneration: true}, nil
		})

		d1, err := mStore.Register(mCtx, RegisterRequest{
			Owner:      mOwner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  mExp,
		})
		testutil.FailErr(t, "Register simultaneous decision watch 1", err)
		d2, err := mStore.Register(mCtx, RegisterRequest{
			Owner:      mOwner,
			Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}},
			Repeat:     true,
			ExpiresAt:  mExp,
		})
		testutil.FailErr(t, "Register simultaneous decision watch 2", err)
		i1, err := mStore.Register(mCtx, RegisterRequest{
			Owner:      mOwner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  mExp,
		})
		testutil.FailErr(t, "Register simultaneous idle watch 1", err)
		i2, err := mStore.Register(mCtx, RegisterRequest{
			Owner:      mOwner,
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Repeat:     true,
			ExpiresAt:  mExp,
		})
		testutil.FailErr(t, "Register simultaneous idle watch 2", err)

		// Immediate simultaneous two-handle selection: durable matches keep both watches, while Winner.Report presents once.
		req1 := api.WorkerDecisionRequest{Question: "Approve simultaneous deploy?", Options: []string{"yes", "no"}}
		occ1 := DecisionOccurrenceID("job-sim-1", req1)
		_, err = mStore.RecordWorkerDecisionOpened(mCtx, mOwner.SessionID, "worker-m", "job-sim-1", req1)
		testutil.FailErr(t, "RecordWorkerDecisionOpened simultaneous ep1", err)
		selImm, err := mStore.SelectOrPark(mCtx, SelectRequest{
			Owner:     mOwner,
			Handles:   []string{d1.Handle, d2.Handle},
			AllowPark: false,
			ParkLease: awaitstore.Lease{ToolCallID: "tool-sim-imm"},
		})
		testutil.FailErr(t, "SelectOrPark simultaneous immediate", err)
		if len(selImm.Matches) != 2 || len(selImm.Winner.Handles) != 2 {
			t.Fatalf("simultaneous immediate = (matches=%d, handles=%v), want (2, 2)", len(selImm.Matches), selImm.Winner.Handles)
		}
		if selImm.Matches[0].ReceiptHandle == "" || selImm.Matches[1].ReceiptHandle == "" || selImm.Matches[0].ReceiptHandle == selImm.Matches[1].ReceiptHandle {
			t.Fatalf("expected distinct per-watch durable receipts, got %q and %q", selImm.Matches[0].ReceiptHandle, selImm.Matches[1].ReceiptHandle)
		}
		var repImm watchWinnerReport
		testutil.FailErr(t, "unmarshal immediate winner report", json.Unmarshal([]byte(selImm.Winner.Report), &repImm))
		if len(repImm.Matches) != 1 || repImm.Matches[0].OccurrenceID != occ1 || repImm.Matches[0].Outcome != "needs_decision" || repImm.Matches[0].ReceiptHandle == "" {
			t.Fatalf("immediate winner report matches = %+v, want single match with receipt for %q", repImm.Matches, occ1)
		}
		immHandles := WinnerMatchReceiptHandles(selImm.Winner.Report)
		if len(immHandles) != 1 || immHandles[0] != repImm.Matches[0].ReceiptHandle {
			t.Fatalf("immediate visible receipt handles = %v, want [%q]", immHandles, repImm.Matches[0].ReceiptHandle)
		}
		// Replay under revoked authority redacts the winner report and strips all receipt handles.
		mStore.SetAuthorityChecker(func(context.Context, Registration) (bool, string, error) { return false, "revoked", nil })
		selReplay, err := mStore.SelectOrPark(mCtx, SelectRequest{
			Owner:     mOwner,
			Handles:   []string{d1.Handle, d2.Handle},
			AllowPark: false,
			ParkLease: awaitstore.Lease{ToolCallID: "tool-sim-imm"},
		})
		testutil.FailErr(t, "SelectOrPark simultaneous replay under revoked authority", err)
		var repReplay watchWinnerReport
		testutil.FailErr(t, "unmarshal replay winner report", json.Unmarshal([]byte(selReplay.Winner.Report), &repReplay))
		if len(repReplay.Matches) == 0 {
			t.Fatal("expected redacted replay matches")
		}
		for _, rm := range repReplay.Matches {
			if !rm.Restricted || rm.ReceiptHandle != "" {
				t.Fatalf("revoked replay match leaked unredacted data or receipt: %+v", rm)
			}
		}
		if got := WinnerMatchReceiptHandles(selReplay.Winner.Report); len(got) != 0 {
			t.Fatalf("revoked replay visible receipt handles = %v, want empty", got)
		}
		mStore.SetAuthorityChecker(nil)

		// Exhaustion after simultaneous immediate selection.
		selExhausted, err := mStore.SelectOrPark(mCtx, SelectRequest{Owner: mOwner, Handles: []string{d1.Handle, d2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark simultaneous exhaustion", err)
		if len(selExhausted.Matches) != 0 {
			t.Fatalf("simultaneous watches after selection = %+v, want 0 pending", selExhausted.Matches)
		}

		// Simultaneous two-handle selection on watch-local idle keeps both independent matches in Winner.Report.
		genIdle := bumpWatchParentGen(t, mDB, mOwner.SessionID)
		_, err = mStore.RecordWorkerEvent(mCtx, mOwner.SessionID, WorkerWatchEvent{
			Kind:                "state",
			AllWorkersIdle:      true,
			ParentGeneration:    genIdle,
			HasParentGeneration: true,
		})
		testutil.FailErr(t, "RecordWorkerEvent simultaneous idle", err)
		selIdle, err := mStore.SelectOrPark(mCtx, SelectRequest{Owner: mOwner, Handles: []string{i1.Handle, i2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark simultaneous idle", err)
		var repIdle watchWinnerReport
		testutil.FailErr(t, "unmarshal idle winner report", json.Unmarshal([]byte(selIdle.Winner.Report), &repIdle))
		if len(repIdle.Matches) != 2 {
			t.Fatalf("simultaneous idle winner report matches = %d, want 2 independent matches", len(repIdle.Matches))
		}
		if idleHandles := WinnerMatchReceiptHandles(selIdle.Winner.Report); len(idleHandles) != 2 {
			t.Fatalf("simultaneous idle visible receipt handles = %v, want 2 distinct handles", idleHandles)
		}

		// Parked simultaneous two-handle selection wakes with a distinct later decision presented once.
		var wokeCond awaitstore.Condition
		woke := false
		mStore.SetLeaseWakeHandler(func(_ context.Context, _ awaitstore.Lease, cond awaitstore.Condition) {
			woke = true
			wokeCond = cond
		})
		selPark, err := mStore.SelectOrPark(mCtx, SelectRequest{
			Owner:     mOwner,
			Handles:   []string{d1.Handle, d2.Handle},
			AllowPark: true,
			ParkLease: awaitstore.Lease{SessionID: mOwner.SessionID, ProjectID: mOwner.ProjectID, Deadline: mExp, ToolCallID: "tool-sim-park"},
		})
		testutil.FailErr(t, "SelectOrPark simultaneous park", err)
		if !selPark.Parked {
			t.Fatal("expected simultaneous watch selection to park when no pending matches exist")
		}
		req2 := api.WorkerDecisionRequest{Question: "Approve parked rollback?", Options: []string{"yes", "no"}}
		occ2 := DecisionOccurrenceID("job-sim-2", req2)
		_, err = mStore.RecordWorkerDecisionOpened(mCtx, mOwner.SessionID, "worker-m", "job-sim-2", req2)
		testutil.FailErr(t, "RecordWorkerDecisionOpened parked ep2", err)
		if !woke {
			t.Fatal("expected parked simultaneous lease to wake on distinct later decision")
		}
		var repParked watchWinnerReport
		testutil.FailErr(t, "unmarshal parked winner report", json.Unmarshal([]byte(wokeCond.Report), &repParked))
		if len(repParked.Matches) != 1 || repParked.Matches[0].OccurrenceID != occ2 || repParked.Matches[0].Outcome != "needs_decision" || repParked.Matches[0].ReceiptHandle == "" {
			t.Fatalf("parked winner report matches = %+v, want single distinct match with receipt for %q", repParked.Matches, occ2)
		}
		if parkedHandles := WinnerMatchReceiptHandles(wokeCond.Report); len(parkedHandles) != 1 || parkedHandles[0] != repParked.Matches[0].ReceiptHandle {
			t.Fatalf("parked visible receipt handles = %v, want [%q]", parkedHandles, repParked.Matches[0].ReceiptHandle)
		}
		selParkedExhausted, err := mStore.SelectOrPark(mCtx, SelectRequest{Owner: mOwner, Handles: []string{d1.Handle, d2.Handle}, AllowPark: false})
		testutil.FailErr(t, "SelectOrPark parked exhaustion", err)
		if len(selParkedExhausted.Matches) != 0 {
			t.Fatalf("parked simultaneous watches after wake = %+v, want 0 pending", selParkedExhausted.Matches)
		}
	})
}

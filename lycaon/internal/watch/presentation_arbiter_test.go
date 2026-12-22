package watch

import (
	"errors"
	"sync"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMarkPresentationAdmittedBindsExactOccurrenceSetNoPrefixCollision(t *testing.T) {
	ctx := t.Context()
	store, _, database, owner := openTestWatchStore(t)

	// Distinct generations of one handle plus overlapping handle names.
	gen1 := "process_done:cmd-1:gen1"
	gen2 := "process_done:cmd-1:gen2"
	exact := "process_done:cmd-1"
	overlap := "process_done:cmd-10"
	claims := make(map[string]PresentationClaim, 4)
	for _, occ := range []string{gen1, gen2, exact, overlap} {
		dec, err := ClaimPresentation(ctx, store, owner, occ, ClaimFallbackKick, false, "")
		testutil.FailErr(t, "claim "+occ, err)
		if !dec.Granted || dec.Claim.ArbitrationID == "" {
			t.Fatalf("claim %s not granted: %+v", occ, dec)
		}
		claims[occ] = dec.Claim
	}

	// MarkPresentationAdmittedByHandle with bare "cmd-1" must acknowledge ONLY
	// the exact "process_done:cmd-1" row — never gen1, gen2, or cmd-10.
	testutil.FailErr(t, "ack exact cmd-1", MarkPresentationAdmittedByHandle(ctx, store, owner.SessionID, "cmd-1", "rcpt-exact"))

	checkState := func(occID, wantState, wantReceipt string) {
		t.Helper()
		var state, rcpt string
		err := database.QueryRowContext(ctx, `
			SELECT state, receipt_id FROM presentation_arbitrations
			WHERE destination_session_id = ? AND occurrence_key = ?`,
			owner.SessionID, "task:"+occID,
		).Scan(&state, &rcpt)
		testutil.FailErr(t, "query state "+occID, err)
		if state != wantState || rcpt != wantReceipt {
			t.Fatalf("%s state/receipt = (%q, %q), want (%q, %q)", occID, state, rcpt, wantState, wantReceipt)
		}
	}

	checkState(exact, "presented", "rcpt-exact")
	checkState(gen1, "reserved", "")
	checkState(gen2, "reserved", "")
	checkState(overlap, "reserved", "")

	// Acknowledging gen1 explicitly via its original PresentationClaim leaves
	// gen2 and cmd-10 reserved.
	testutil.FailErr(t, "ack gen1", MarkPresentationAdmittedClaims(ctx, store, []PresentationClaim{claims[gen1]}, "rcpt-gen1"))
	checkState(gen1, "presented", "rcpt-gen1")
	checkState(gen2, "reserved", "")
	checkState(overlap, "reserved", "")

	// If a host_plan takes over gen2, a stale fallback-kick admission via
	// MarkPresentationAdmittedByHandle OR via the stale fallback PresentationClaim
	// must NOT acknowledge the host_plan row.
	takeover, err := ClaimPresentation(ctx, store, owner, gen2, ClaimWatchEvidence, false, "watch-rcpt")
	testutil.FailErr(t, "host_plan takeover gen2", err)
	if !takeover.Granted || !takeover.TransferredKick {
		t.Fatalf("takeover gen2 = %+v, want Granted=true TransferredKick=true", takeover)
	}
	testutil.FailErr(t, "stale fallback by handle gen2", MarkPresentationAdmittedByHandle(ctx, store, owner.SessionID, gen2, "stale-kick-rcpt"))
	if err := MarkPresentationAdmitted(ctx, store, claims[gen2], "stale-claim-rcpt"); !errors.Is(err, questionledgers.ErrPresentationOwnershipLost) {
		t.Fatalf("stale fallback claim ack err = %v, want ErrPresentationOwnershipLost", err)
	}
	checkState(gen2, "reserved", "watch-rcpt")
}

func TestAmbientAndWatchPathsAgreeOnOccurrenceAndDestination(t *testing.T) {
	ctx := t.Context()
	store, _, database, owner := openTestWatchStore(t)

	// 1. Ambient path reserves and presents worker_terminal:job-agree.
	occID := "worker_terminal:job-agree"
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin ambient tx", err)
	res, err := questionledgers.ArbitratePresentation(
		ctx,
		tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occID},
		owner.SessionID,
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: "worker_outcome:job-agree", ReceiptID: "worker_outcome:job-agree"},
	)
	testutil.FailErr(t, "ambient arbitrate", err)
	if !res.Granted {
		t.Fatalf("ambient claim not granted: %+v", res)
	}
	testutil.FailErr(t, "ambient mark presented", questionledgers.MarkPresentedTx(ctx, tx, res.ArbitrationID, res.Owner(), "worker_outcome:job-agree"))
	testutil.FailErr(t, "commit ambient tx", tx.Commit())

	// 2. Watch path attempting ClaimPresentation on the exact same occurrence
	// and destination sees AlreadyAdmitted=true and is denied.
	watchDec, err := ClaimPresentation(ctx, store, owner, occID, ClaimWatchEvidence, false, "")
	testutil.FailErr(t, "watch claim after ambient", err)
	if watchDec.Granted || !watchDec.AlreadyAdmitted || watchDec.ExistingReceiptID != "worker_outcome:job-agree" {
		t.Fatalf("watch claim after ambient = %+v, want Granted=false AlreadyAdmitted=true ExistingReceiptID=worker_outcome:job-agree", watchDec)
	}
}

func TestWatchCollectTransferBetweenCollectionAndAckRejectsStaleReceipt(t *testing.T) {
	ctx := t.Context()
	store, _, database, owner := openTestWatchStore(t)

	_, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-transfer"}}},
	})
	testutil.FailErr(t, "register watch", err)

	occID := "process_done:cmd-transfer:run-1"
	pres, err := store.RecordProcessCompletion(ctx, owner.SessionID, ProcessCompletionFact{
		OccurrenceID: occID,
		Handle:       "cmd-transfer",
		Outcome:      "satisfied",
		Report:       "done",
	})
	testutil.FailErr(t, "record process completion", err)
	if !pres.Claimed {
		t.Fatalf("expected watch to claim %s", occID)
	}

	// Collector 1 reserves the batch and receives fenced PresentationClaims.
	batch1, ok, err := ReserveCollectBatch(ctx, store, owner, "req-collector-1")
	testutil.FailErr(t, "reserve batch 1", err)
	if !ok || len(batch1.Matches) != 1 || len(batch1.PresentationClaims) != 1 {
		t.Fatalf("batch1 = %+v ok=%v, want 1 match and 1 fenced claim", batch1, ok)
	}
	staleClaim := batch1.PresentationClaims[0]

	// Ownership transfers before collector 1 acknowledges: batch1 is released and
	// collector 2 reserves the same occurrence under a new delivery and generation.
	testutil.FailErr(t, "release batch 1", ReleaseCollectBatch(ctx, store, owner.SessionID, batch1.DeliveryID))
	batch2, ok, err := ReserveCollectBatch(ctx, store, owner, "req-collector-2")
	testutil.FailErr(t, "reserve batch 2", err)
	if !ok || len(batch2.PresentationClaims) != 1 {
		t.Fatalf("batch2 = %+v ok=%v, want 1 fenced claim", batch2, ok)
	}
	if batch2.PresentationClaims[0].Owner.Generation <= staleClaim.Owner.Generation {
		t.Fatalf("batch2 generation = %d, want > stale %d", batch2.PresentationClaims[0].Owner.Generation, staleClaim.Owner.Generation)
	}

	// Stale collector 1 receipt cannot consume collector 2's reservation.
	if err := MarkPresentationAdmitted(ctx, store, staleClaim, batch1.DeliveryID); !errors.Is(err, questionledgers.ErrPresentationOwnershipLost) {
		t.Fatalf("stale collector ack err = %v, want ErrPresentationOwnershipLost", err)
	}
	var state, receipt string
	testutil.FailErr(t, "query ledger after stale ack", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE arbitration_id = ?`, staleClaim.ArbitrationID).Scan(&state, &receipt))
	if state != "reserved" || receipt != batch2.DeliveryID {
		t.Fatalf("ledger after stale ack = (%q, %q), want (reserved, %q)", state, receipt, batch2.DeliveryID)
	}

	// Collector 2 commits cleanly and transitions the arbitration to presented.
	testutil.FailErr(t, "commit batch 2", CommitCollectBatch(ctx, store, owner.SessionID, batch2.DeliveryID))
	testutil.FailErr(t, "query ledger after batch2 commit", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE arbitration_id = ?`, staleClaim.ArbitrationID).Scan(&state, &receipt))
	if state != "presented" || receipt != batch2.DeliveryID {
		t.Fatalf("ledger after batch2 commit = (%q, %q), want (presented, %q)", state, receipt, batch2.DeliveryID)
	}
}

func TestWatchSimultaneousCollectorsThroughReserveCollectBatch(t *testing.T) {
	ctx := t.Context()
	store, _, database, owner := openTestWatchStore(t)

	_, err := store.Register(ctx, RegisterRequest{
		Owner:      owner,
		Delivery:   DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-race"}}},
	})
	testutil.FailErr(t, "register watch", err)

	occID := "process_done:cmd-race:run-1"
	pres, err := store.RecordProcessCompletion(ctx, owner.SessionID, ProcessCompletionFact{
		OccurrenceID: occID,
		Handle:       "cmd-race",
		Outcome:      "satisfied",
		Report:       "done",
	})
	testutil.FailErr(t, "record process completion", err)
	if !pres.Claimed {
		t.Fatalf("expected watch to claim %s", occID)
	}

	// Two simultaneous collectors race on distinct request keys.
	type result struct {
		batch CollectedBatch
		ok    bool
		err   error
	}
	results := make([]result, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, reqKey := range []string{"req-sim-1", "req-sim-2"} {
		wg.Add(1)
		go func(idx int, key string) {
			defer wg.Done()
			<-start
			b, ok, err := ReserveCollectBatch(ctx, store, owner, key)
			results[idx] = result{batch: b, ok: ok, err: err}
		}(i, reqKey)
	}
	close(start)
	wg.Wait()

	var winners []CollectedBatch
	for i, r := range results {
		testutil.FailErr(t, "simultaneous collector", r.err)
		if r.ok {
			winners = append(winners, r.batch)
		}
		_ = i
	}
	if len(winners) != 1 {
		t.Fatalf("simultaneous collector winners = %d, want exactly 1 (results=%+v)", len(winners), results)
	}
	winner := winners[0]
	if len(winner.PresentationClaims) != 1 {
		t.Fatalf("winner claims = %+v, want 1", winner.PresentationClaims)
	}
	testutil.FailErr(t, "commit winner", CommitCollectBatch(ctx, store, owner.SessionID, winner.DeliveryID))

	var state, receipt string
	testutil.FailErr(t, "query final ledger", database.QueryRowContext(ctx, `
		SELECT state, receipt_id FROM presentation_arbitrations
		WHERE arbitration_id = ?`, winner.PresentationClaims[0].ArbitrationID).Scan(&state, &receipt))
	if state != "presented" || receipt != winner.DeliveryID {
		t.Fatalf("final ledger = (%q, %q), want (presented, %q)", state, receipt, winner.DeliveryID)
	}
}

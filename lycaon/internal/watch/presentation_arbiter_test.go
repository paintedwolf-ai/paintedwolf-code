package watch

import (
	"testing"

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
	for _, occ := range []string{gen1, gen2, exact, overlap} {
		dec, err := ClaimPresentation(ctx, store, owner, occ, ClaimFallbackKick, false, "")
		testutil.FailErr(t, "claim "+occ, err)
		if !dec.Granted {
			t.Fatalf("claim %s not granted: %+v", occ, dec)
		}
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

	// Acknowledging gen1 explicitly via MarkPresentationAdmittedOccurrences
	// leaves gen2 and cmd-10 reserved.
	testutil.FailErr(t, "ack gen1", MarkPresentationAdmittedOccurrences(ctx, store, owner, []string{gen1}, "rcpt-gen1"))
	checkState(gen1, "presented", "rcpt-gen1")
	checkState(gen2, "reserved", "")
	checkState(overlap, "reserved", "")

	// If a host_plan takes over gen2, a stale fallback-kick admission via
	// MarkPresentationAdmittedByHandle must NOT acknowledge the host_plan row.
	takeover, err := ClaimPresentation(ctx, store, owner, gen2, ClaimWatchEvidence, false, "watch-rcpt")
	testutil.FailErr(t, "host_plan takeover gen2", err)
	if !takeover.Granted || !takeover.TransferredKick {
		t.Fatalf("takeover gen2 = %+v, want Granted=true TransferredKick=true", takeover)
	}
	testutil.FailErr(t, "stale fallback ack gen2", MarkPresentationAdmittedByHandle(ctx, store, owner.SessionID, gen2, "stale-kick-rcpt"))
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

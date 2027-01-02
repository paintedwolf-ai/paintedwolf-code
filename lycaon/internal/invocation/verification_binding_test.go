package invocation_test

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecordVerificationSettlementRejectsInvalidRowAndPreservesProvisional(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)

	store := invocation.NewSQLRecorder(database).VerificationBindings()
	now := time.Now().UTC()

	inserted, err := store.RecordVerificationSettlement(ctx, invocation.VerificationSettlement{
		ProgramID:            "prog-1",
		TerminalOccurrenceID: "reconciled:1",
		SessionID:            "session-1",
		RootSessionID:        "session-1",
		RunDisposition:       "exact",
		ExecutionState:       "executed",
		ObservedVerdict:      "passed",
		ObjectiveDecision:    "verified",
		SettledAt:            now,
	})
	testutil.FailErr(t, "insert provisional settlement", err)
	if !inserted {
		t.Fatal("provisional settlement was not inserted")
	}

	// An invalid CHECK value must fail and roll back the provisional deletion.
	inserted, err = store.RecordVerificationSettlement(ctx, invocation.VerificationSettlement{
		ProgramID:            "prog-1",
		TerminalOccurrenceID: "term-1",
		SessionID:            "session-1",
		RootSessionID:        "session-1",
		RunDisposition:       "not-a-valid-disposition",
		ExecutionState:       "executed",
		SettledAt:            now.Add(time.Second),
	})
	if err == nil {
		t.Fatal("expected invalid run_disposition to return an error")
	}
	if inserted {
		t.Fatal("invalid settlement reported inserted=true")
	}

	list, err := store.ListVerificationSettlements(ctx, "session-1")
	testutil.FailErr(t, "list settlements after failed final insert", err)
	if len(list) != 1 || list[0].TerminalOccurrenceID != "reconciled:1" {
		t.Fatalf("settlements after rejected insert = %+v, want provisional reconciled:1 preserved", list)
	}

	// A valid final settlement replaces the provisional row, and a duplicate key is ignored.
	finalRec := invocation.VerificationSettlement{
		ProgramID:            "prog-1",
		TerminalOccurrenceID: "term-1",
		SessionID:            "session-1",
		RootSessionID:        "session-1",
		RunDisposition:       "exact",
		ExecutionState:       "executed",
		ObservedVerdict:      "passed",
		ObjectiveDecision:    "verified",
		SettledAt:            now.Add(2 * time.Second),
	}
	inserted, err = store.RecordVerificationSettlement(ctx, finalRec)
	testutil.FailErr(t, "insert valid final settlement", err)
	if !inserted {
		t.Fatal("valid final settlement was not inserted")
	}
	dupInserted, err := store.RecordVerificationSettlement(ctx, finalRec)
	testutil.FailErr(t, "duplicate final settlement", err)
	if dupInserted {
		t.Fatal("duplicate final settlement reported inserted=true")
	}
}

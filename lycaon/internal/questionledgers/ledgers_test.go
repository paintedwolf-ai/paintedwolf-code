package questionledgers_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testutil"
)

func openLedgerTestDB(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		testutil.FailErr(t, "open db", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func seedSession(t *testing.T, store *db.Store, sessionID, parentID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(ctx, `
		INSERT INTO sessions (id, parent_session_id, title, created_at, updated_at)
		VALUES (?, NULLIF(?, ''), ?, ?, ?)`,
		sessionID, parentID, "session-"+sessionID, now, now,
	)
	if err != nil {
		testutil.FailErr(t, "seed session", err)
	}
}

func seedWorkerJob(t *testing.T, store *db.Store, jobID, parentID, childID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, parent_session_id, child_session_id, agent_type, status, created_at)
		VALUES (?, ?, NULLIF(?, ''), 'implement', 'running', ?)`,
		jobID, parentID, childID, now,
	)
	if err != nil {
		testutil.FailErr(t, "seed worker job", err)
	}
}

func TestEventLogIdempotencyAndGaplessPerSessionSeq(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "sess-a", "")
	seedSession(t, store, "sess-b", "")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	ev1, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:              "worker_finished",
		TaskID:            "job-1",
		Round:             1,
		SourceRecordID:    "res-1",
		TaskOutcome:       "succeeded",
		VisibleSessionIDs: []string{"sess-a"},
	})
	if err != nil {
		testutil.FailErr(t, "append ev1", err)
	}
	if !ev1.Inserted || ev1.SessionSeqs["sess-a"] != 1 {
		t.Fatalf("ev1 = %+v, want Inserted=true seq=1", ev1)
	}

	// Repeated callback with identical idempotency key must not insert a duplicate.
	ev1Dup, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:              "worker_finished",
		TaskID:            "job-1",
		Round:             1,
		SourceRecordID:    "res-1",
		TaskOutcome:       "succeeded",
		VisibleSessionIDs: []string{"sess-a"},
	})
	if err != nil {
		testutil.FailErr(t, "append ev1 dup", err)
	}
	if ev1Dup.Inserted || ev1Dup.GlobalSeq != ev1.GlobalSeq || ev1Dup.SessionSeqs["sess-a"] != 1 {
		t.Fatalf("ev1Dup = %+v, want duplicate suppressed with same global/session seq", ev1Dup)
	}

	// Interleaved events for sess-b must not create gaps in sess-a's seq.
	for i := 0; i < 3; i++ {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:              "scan_finished",
			TaskID:            fmt.Sprintf("scan-b-%d", i),
			SourceRecordID:    fmt.Sprintf("scan-b-%d", i),
			TaskOutcome:       "succeeded",
			VisibleSessionIDs: []string{"sess-b"},
		}); err != nil {
			testutil.FailErr(t, "append sess-b event", err)
		}
	}

	ev2, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:              "notice",
		TaskID:            "job-1",
		Round:             1,
		SourceRecordID:    "notice-1",
		VisibleSessionIDs: []string{"sess-a"},
	})
	if err != nil {
		testutil.FailErr(t, "append ev2", err)
	}
	if ev2.SessionSeqs["sess-a"] != 2 {
		t.Fatalf("sess-a second seq = %d, want 2 (gap-free despite sess-b events)", ev2.SessionSeqs["sess-a"])
	}
	if ev2.GlobalSeq <= ev1.GlobalSeq+3 {
		t.Fatalf("expected internal global_seq to advance across sess-b events: ev1=%d ev2=%d", ev1.GlobalSeq, ev2.GlobalSeq)
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}
}

func TestEventLogEpochResetComparesByEqualityNeverOrder(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "sess-1", "")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	firstEpoch, err := questionledgers.ResetEpochTx(ctx, tx, "zzzz-epoch-old")
	if err != nil {
		testutil.FailErr(t, "set initial epoch", err)
	}
	// Reset to a lexicographically LOWER opaque epoch ID.
	secondEpoch, err := questionledgers.ResetEpochTx(ctx, tx, "0000-epoch-new")
	if err != nil {
		testutil.FailErr(t, "reset epoch", err)
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}
	if secondEpoch == firstEpoch {
		t.Fatalf("expected distinct epoch after reset, both %q", secondEpoch)
	}
	if !(secondEpoch < firstEpoch) {
		t.Fatalf("control precondition failed: expected %q < %q", secondEpoch, firstEpoch)
	}
}

func TestEventLogRetentionPreservesVerificationOpenObligationsAndAudit(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	seedWorkerJob(t, store, "job-dec", "coord-1", "worker-1")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	verifEv, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:              "verification_recorded",
		SourceRecordID:    "verif-1",
		IsVerification:    true,
		VisibleSessionIDs: []string{"coord-1"},
	})
	if err != nil {
		testutil.FailErr(t, "append verification event", err)
	}
	auditEv, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:              "notice",
		SourceRecordID:    "audit-1",
		AuditReferenced:   true,
		VisibleSessionIDs: []string{"coord-1"},
	})
	if err != nil {
		testutil.FailErr(t, "append audit event", err)
	}
	decID, err := questionledgers.RecordDecisionOpenedTx(ctx, tx, questionledgers.DecisionOpenInput{
		ParentSessionID: "coord-1",
		ChildSessionID:  "worker-1",
		JobID:           "job-dec",
		Question:        "Proceed?",
		Options:         []string{"yes", "no"},
		BlockerClass:    "decision",
	})
	if err != nil {
		testutil.FailErr(t, "record decision opened", err)
	}
	// Add 15 settled unreferenced events and prune with bound=5.
	for i := 0; i < 15; i++ {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:              "notice",
			SourceRecordID:    fmt.Sprintf("settled-%d", i),
			VisibleSessionIDs: []string{"coord-1"},
		}); err != nil {
			testutil.FailErr(t, "append settled event", err)
		}
	}
	pruned, err := questionledgers.PruneSettledEventsTx(ctx, tx, "coord-1", questionledgers.RetentionOptions{Limit: 5})
	if err != nil {
		testutil.FailErr(t, "prune settled events", err)
	}
	if pruned != 10 {
		t.Fatalf("pruned = %d, want 10 unreferenced settled rows", pruned)
	}

	// Verify verification, audit, and open-decision events all survived.
	for name, checkSQL := range map[string]string{
		"verification": fmt.Sprintf("SELECT COUNT(*) FROM event_log WHERE global_seq = %d", verifEv.GlobalSeq),
		"audit":        fmt.Sprintf("SELECT COUNT(*) FROM event_log WHERE global_seq = %d", auditEv.GlobalSeq),
		"decision":     fmt.Sprintf("SELECT COUNT(*) FROM event_log WHERE requirement_id = '%s'", decID),
	} {
		var count int
		if err := tx.QueryRowContext(ctx, checkSQL).Scan(&count); err != nil {
			testutil.FailErr(t, "check "+name, err)
		}
		if count != 1 {
			t.Fatalf("expected %s event to survive retention pruning, got count=%d", name, count)
		}
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}
}

func TestPresentationArbiterHostOnlyPrimaryAndAgentReferenceMatches(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "coord-2", "")

	occ := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "job-42"}

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}

	// Control: an agent watch attempting to claim primary presentation is refused.
	_, err = questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAgentWatch,
		ID:   "watch-agent-1",
	})
	if !errors.Is(err, questionledgers.ErrAgentPrimaryClaimRefused) {
		t.Fatalf("agent primary claim err = %v, want ErrAgentPrimaryClaimRefused", err)
	}

	// Ambient pending reservation converts to host plan and suppresses ambient.
	res, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbientPending,
	})
	if err != nil || !res.Granted {
		t.Fatalf("ambient_pending reserve = (%+v, %v), want Granted=true", res, err)
	}
	planRes, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind:      questionledgers.ClaimantHostPlan,
		ID:        "promotion_pending",
		ReceiptID: "rcpt-plan-1",
	})
	if err != nil || !planRes.Granted || !planRes.SuppressedAmbient {
		t.Fatalf("host_plan claim = (%+v, %v), want Granted=true SuppressedAmbient=true", planRes, err)
	}
	if err := questionledgers.MarkPresentedTx(ctx, tx, planRes.ArbitrationID, "rcpt-plan-1"); err != nil {
		testutil.FailErr(t, "mark presented", err)
	}

	// Second primary claim for the same destination is denied.
	dupRes, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
	})
	if err != nil || dupRes.Granted || dupRes.State != questionledgers.PresentationPresented {
		t.Fatalf("duplicate primary claim = (%+v, %v), want Granted=false State=presented", dupRes, err)
	}

	// Independent destination gets its own primary presentation.
	otherRes, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-2", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
	})
	if err != nil || !otherRes.Granted {
		t.Fatalf("second destination claim = (%+v, %v), want Granted=true", otherRes, err)
	}

	// Agent watch records a reference match without affecting primary presentation.
	matchID, err := questionledgers.RecordReferenceMatchTx(ctx, tx, questionledgers.ReferenceMatchInput{
		Occurrence:           occ,
		DestinationSessionID: "coord-1",
		WatchID:              "watch-agent-1",
		PresentationID:       planRes.ArbitrationID,
		ProjectedRowsJSON:    `[{"id":"job-42"}]`,
		CausalAncestry:       []string{"watch-agent-1"},
	})
	if err != nil || matchID == "" {
		t.Fatalf("record reference match = (%q, %v), want non-empty matchID", matchID, err)
	}

	// Verify arbiter wrote nothing to worker_outcome_deliveries or worker_result_dispositions.
	for _, tbl := range []string{"worker_outcome_deliveries", "worker_result_dispositions"} {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&count); err != nil {
			testutil.FailErr(t, "check "+tbl, err)
		}
		if count != 0 {
			t.Fatalf("presentation arbiter mutated %s: count=%d, want 0", tbl, count)
		}
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}
}

func TestDecisionLogRollbackAtomicity(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	seedWorkerJob(t, store, "job-rb", "coord-1", "worker-1")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	if _, err := questionledgers.RecordDecisionOpenedTx(ctx, tx, questionledgers.DecisionOpenInput{
		ParentSessionID: "coord-1",
		ChildSessionID:  "worker-1",
		JobID:           "job-rb",
		Question:        "Rollback test?",
	}); err != nil {
		testutil.FailErr(t, "record decision", err)
	}
	if err := tx.Rollback(); err != nil {
		testutil.FailErr(t, "rollback", err)
	}

	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	defer func() { _ = rtx.Rollback() }()
	var decCount, evCount int
	_ = rtx.QueryRowContext(ctx, "SELECT COUNT(*) FROM worker_decision_log").Scan(&decCount)
	_ = rtx.QueryRowContext(ctx, "SELECT COUNT(*) FROM event_log").Scan(&evCount)
	if decCount != 0 || evCount != 0 {
		t.Fatalf("rolled-back tx left rows: worker_decision_log=%d event_log=%d", decCount, evCount)
	}
}

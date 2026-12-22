package questionledgers_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func openLedgerTestDB(t *testing.T) *db.Store {
	t.Helper()
	return testdbfixture.Open(t, "store.db")
}

func seedSession(t *testing.T, store *db.Store, sessionID, parentID string) {
	t.Helper()
	if parentID == "" {
		testdbseed.InsertSession(t, store, sessionID, testdbseed.DefaultProjectID)
		return
	}
	testdbseed.InsertProject(t, store, testdbseed.DefaultProjectID)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(context.Background(), `
		INSERT INTO sessions (
			id, project_id, owner_person_id, parent_session_id, root_session_id,
			posture, status, created_at, activity_at, updated_at, mode
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), ?, ?, 'build', 'idle', ?, ?, ?, NULL)`,
		sessionID, testdbseed.DefaultProjectID, parentID, parentID, now, now, now,
	)
	if err != nil {
		testutil.FailErr(t, "seed child session", err)
	}
}

func seedWorkerJob(t *testing.T, store *db.Store, jobID, parentID, childID string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(context.Background(), `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
		VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), 'implementer', '', '', 'running', ?)`,
		jobID, testdbseed.DefaultProjectID, parentID, childID, now,
	)
	if err != nil {
		testutil.FailErr(t, "seed worker job", err)
	}
}

func seedScanBinding(t *testing.T, store *db.Store, scanID, sessionID string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(context.Background(), `
		INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
		VALUES (?, '/tmp/scan', '["security"]', 'complete', ?, ?)`,
		scanID, now, "rk-"+scanID,
	)
	if err != nil {
		testutil.FailErr(t, "seed code_scan", err)
	}
	_, err = store.ExecContext(context.Background(), `
		INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, ?, ?)`,
		sessionID, scanID, now,
	)
	if err != nil {
		testutil.FailErr(t, "seed session_scan_binding", err)
	}
}

func TestAppendEventRejectsUnknownKindsBlankSourceAndMismatchedShape(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "sess-a", "")
	seedSession(t, store, "child-a", "sess-a")
	seedWorkerJob(t, store, "job-1", "sess-a", "child-a")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	defer func() { _ = tx.Rollback() }()

	cases := []struct {
		name string
		in   questionledgers.EventInput
	}{
		{"unknown kind", questionledgers.EventInput{Kind: "invented_kind", SourceRecordID: "s1"}},
		{"blank source_record_id", questionledgers.EventInput{Kind: "notice", TaskID: "job-1"}},
		{"missing task_outcome on worker_finished", questionledgers.EventInput{Kind: "worker_finished", TaskID: "job-1", SourceRecordID: "r1"}},
		{"invalid task_outcome", questionledgers.EventInput{Kind: "worker_finished", TaskID: "job-1", SourceRecordID: "r1", TaskOutcome: "bogus"}},
		{"unexpected task_outcome on notice", questionledgers.EventInput{Kind: "notice", TaskID: "job-1", SourceRecordID: "n1", TaskOutcome: "succeeded"}},
		{"missing requirement_id on promotion_opened", questionledgers.EventInput{Kind: "promotion_opened", TaskID: "job-1", SourceRecordID: "p1", RequirementState: "open"}},
		{"unknown worker job topology", questionledgers.EventInput{Kind: "notice", TaskID: "job-missing", SourceRecordID: "n2"}},
	}
	for _, tc := range cases {
		if _, err := questionledgers.AppendEventTx(ctx, tx, tc.in); err == nil {
			t.Fatalf("case %q: expected error, got nil", tc.name)
		}
	}
}

func TestEventLogAuthoritativeAudienceGaplessSeqAndImmutableRetryAfterPrune(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "sess-a", "")
	seedSession(t, store, "child-a", "sess-a")
	seedSession(t, store, "sess-b", "")
	seedWorkerJob(t, store, "job-a", "sess-a", "child-a")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	ev1, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "worker_finished",
		TaskID:         "job-a",
		Round:          1,
		SourceRecordID: "res-1",
		TaskOutcome:    "succeeded",
	})
	if err != nil {
		testutil.FailErr(t, "append ev1", err)
	}
	if !ev1.Inserted || ev1.SessionSeqs["sess-a"] != 1 || ev1.SessionSeqs["child-a"] != 1 {
		t.Fatalf("ev1 = %+v, want Inserted=true seq=1 for parent and child", ev1)
	}
	if _, leaked := ev1.SessionSeqs["sess-b"]; leaked {
		t.Fatalf("ev1 leaked to unrelated sess-b: %+v", ev1.SessionSeqs)
	}

	// promotion_opened is coordinator-only (never allocated to child-a).
	promoEv, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:             "promotion_opened",
		TaskID:           "job-a",
		RequirementID:    "promotion:res-1",
		Round:            1,
		SourceRecordID:   "res-1",
		RequirementState: "open",
	})
	if err != nil {
		testutil.FailErr(t, "append promotion_opened", err)
	}
	if promoEv.SessionSeqs["sess-a"] != 2 {
		t.Fatalf("promoEv sess-a seq = %d, want 2", promoEv.SessionSeqs["sess-a"])
	}
	if _, childSaw := promoEv.SessionSeqs["child-a"]; childSaw {
		t.Fatalf("promotion_opened must not be visible to worker child-a: %+v", promoEv.SessionSeqs)
	}

	// Interleaved events for sess-b must not create gaps in sess-a or child-a.
	for i := 0; i < 3; i++ {
		scanID := fmt.Sprintf("scan-b-%d", i)
		if err := tx.Commit(); err != nil {
			testutil.FailErr(t, "commit before seedScan", err)
		}
		seedScanBinding(t, store, scanID, "sess-b")
		tx, err = store.BeginTx(ctx, nil)
		if err != nil {
			testutil.FailErr(t, "re-begin tx", err)
		}
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "scan_finished",
			TaskID:         scanID,
			SourceRecordID: scanID,
			TaskOutcome:    "succeeded",
		}); err != nil {
			testutil.FailErr(t, "append sess-b scan event", err)
		}
	}

	// Notice on job-a: sess-a gets seq 3, child-a gets seq 2 (gapless!).
	ev2, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "notice",
		TaskID:         "job-a",
		Round:          1,
		SourceRecordID: "notice-1",
	})
	if err != nil {
		testutil.FailErr(t, "append ev2", err)
	}
	if ev2.SessionSeqs["sess-a"] != 3 || ev2.SessionSeqs["child-a"] != 2 {
		t.Fatalf("ev2 seqs = %+v, want sess-a=3 child-a=2", ev2.SessionSeqs)
	}

	// Add enough settled notices and prune with limit=1 so ev1 is evicted, then
	// retry ev1's idempotency key: it must stay immutable (Inserted=false, no new seq).
	for i := 0; i < 4; i++ {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "notice",
			TaskID:         "job-a",
			Round:          1,
			SourceRecordID: fmt.Sprintf("settled-%d", i),
		}); err != nil {
			testutil.FailErr(t, "append settled", err)
		}
	}
	if _, err := questionledgers.PruneSettledEventsTx(ctx, tx, "sess-a", questionledgers.RetentionOptions{Limit: 1}); err != nil {
		testutil.FailErr(t, "prune sess-a", err)
	}
	if _, err := questionledgers.PruneSettledEventsTx(ctx, tx, "child-a", questionledgers.RetentionOptions{Limit: 1}); err != nil {
		testutil.FailErr(t, "prune child-a", err)
	}

	retryAfterPrune, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "worker_finished",
		TaskID:         "job-a",
		Round:          1,
		SourceRecordID: "res-1",
		TaskOutcome:    "succeeded",
	})
	if err != nil {
		testutil.FailErr(t, "retry after prune", err)
	}
	if retryAfterPrune.Inserted || retryAfterPrune.GlobalSeq != ev1.GlobalSeq || len(retryAfterPrune.SessionSeqs) != 0 {
		t.Fatalf("retryAfterPrune = %+v, want Inserted=false same GlobalSeq and no re-allocated session seqs", retryAfterPrune)
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}
}

func TestEpochResetLowerOpaqueIDReusedSeqAndScopedRetention(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	seedWorkerJob(t, store, "job-1", "coord-1", "worker-1")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	oldEpoch, err := questionledgers.ResetEpochTx(ctx, tx, "zzzz-epoch-old")
	if err != nil {
		testutil.FailErr(t, "set old epoch", err)
	}
	// Write a protected verification row and 5 settled rows in old epoch.
	oldVerif, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "verification_recorded",
		SourceRecordID: "verif-old-1",
		SessionID:      "coord-1",
	})
	if err != nil {
		testutil.FailErr(t, "append old verif", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "notice",
			TaskID:         "job-1",
			Round:          1,
			SourceRecordID: fmt.Sprintf("old-settled-%d", i),
		}); err != nil {
			testutil.FailErr(t, "append old settled", err)
		}
	}

	// Reset to a lexicographically LOWER opaque epoch ID.
	newEpoch, err := questionledgers.ResetEpochTx(ctx, tx, "0000-epoch-new")
	if err != nil {
		testutil.FailErr(t, "reset to lower epoch", err)
	}
	if newEpoch == oldEpoch || !(newEpoch < oldEpoch) {
		t.Fatalf("epoch control failed: old=%q new=%q", oldEpoch, newEpoch)
	}
	// Control: reusing a previously active epoch (A -> B -> A) must be refused
	// so prior cursors and dedup keys are never revived.
	if _, err := questionledgers.ResetEpochTx(ctx, tx, oldEpoch); !errors.Is(err, questionledgers.ErrEpochAlreadyUsed) {
		t.Fatalf("reusing old epoch %q err = %v, want ErrEpochAlreadyUsed", oldEpoch, err)
	}

	// New epoch reuses seq 1, 2, 3.
	for i := 1; i <= 3; i++ {
		ev, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind:           "notice",
			TaskID:         "job-1",
			Round:          1,
			SourceRecordID: fmt.Sprintf("new-settled-%d", i),
		})
		if err != nil {
			testutil.FailErr(t, "append new settled", err)
		}
		if ev.SessionSeqs["coord-1"] != int64(i) {
			t.Fatalf("new epoch seq = %d, want %d", ev.SessionSeqs["coord-1"], i)
		}
	}

	// Prune with limit=3: all 3 current-epoch settled rows must survive (prior
	// epoch rows must NOT count against current epoch's limit), and prior
	// protected verification row must also survive.
	pruned, err := questionledgers.PruneSettledEventsTx(ctx, tx, "coord-1", questionledgers.RetentionOptions{Limit: 3})
	if err != nil {
		testutil.FailErr(t, "prune new epoch", err)
	}
	if pruned != 0 {
		t.Fatalf("pruned = %d, want 0 (current epoch has 3 settled rows <= limit 3)", pruned)
	}

	var curCount, oldVerifCount int
	_ = tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM event_log_audience a
		JOIN event_log e ON e.global_seq = a.global_seq
		WHERE a.session_id = 'coord-1' AND e.epoch = ?`, newEpoch).Scan(&curCount)
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_log WHERE global_seq = ?`, oldVerif.GlobalSeq).Scan(&oldVerifCount)
	if curCount != 3 || oldVerifCount != 1 {
		_ = tx.Rollback()
		t.Fatalf("post-prune counts: current_epoch=%d (want 3), old_verif=%d (want 1)", curCount, oldVerifCount)
	}
	// Verify pending presentation reservation keyed on private EventOccurrence(global_seq)
	// survives pruning regardless of visibility basis.
	pinnedEv, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "notice", TaskID: "job-1", Round: 1, SourceRecordID: "pinned-res-1",
	})
	if err != nil {
		_ = tx.Rollback()
		testutil.FailErr(t, "append pinned event", err)
	}
	if _, err := questionledgers.ArbitratePresentation(ctx, tx, questionledgers.EventOccurrence(pinnedEv.GlobalSeq), "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbientPending,
	}); err != nil {
		_ = tx.Rollback()
		testutil.FailErr(t, "reserve pinned event", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind: "notice", TaskID: "job-1", Round: 1, SourceRecordID: fmt.Sprintf("after-pin-%d", i),
		}); err != nil {
			_ = tx.Rollback()
			testutil.FailErr(t, "append after-pin", err)
		}
	}
	if _, err := questionledgers.PruneSettledEventsTx(ctx, tx, "coord-1", questionledgers.RetentionOptions{Limit: 1}); err != nil {
		_ = tx.Rollback()
		testutil.FailErr(t, "prune with reservation", err)
	}
	var pinnedStill int
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_log WHERE global_seq = ?`, pinnedEv.GlobalSeq).Scan(&pinnedStill)
	if pinnedStill != 1 {
		_ = tx.Rollback()
		t.Fatalf("reserved event global_seq=%d was dropped by pruning", pinnedEv.GlobalSeq)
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

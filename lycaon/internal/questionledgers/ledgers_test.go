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

func seedWorkerJobTx(t *testing.T, tx *sql.Tx, jobID, parentID string) {
	t.Helper()
	_, err := tx.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, status, created_at)
		VALUES (?, ?, ?, 'implementer', '', '', 'complete', ?)`,
		jobID, testdbseed.DefaultProjectID, parentID, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "seed worker job in tx", err)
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
	// Write a row an audit refers to and 5 settled rows in old epoch.
	oldAudited, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:            "notice",
		TaskID:          "job-1",
		SourceRecordID:  "audited-old-1",
		AuditReferenced: true,
	})
	if err != nil {
		testutil.FailErr(t, "append old audited", err)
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
	// audited row must also survive.
	pruned, err := questionledgers.PruneSettledEventsTx(ctx, tx, "coord-1", questionledgers.RetentionOptions{Limit: 3})
	if err != nil {
		testutil.FailErr(t, "prune new epoch", err)
	}
	if pruned != 0 {
		t.Fatalf("pruned = %d, want 0 (current epoch has 3 settled rows <= limit 3)", pruned)
	}

	var curCount, oldAuditedCount int
	_ = tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM event_log_audience a
		JOIN event_log e ON e.global_seq = a.global_seq
		WHERE a.session_id = 'coord-1' AND e.epoch = ?`, newEpoch).Scan(&curCount)
	_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_log WHERE global_seq = ?`, oldAudited.GlobalSeq).Scan(&oldAuditedCount)
	if curCount != 3 || oldAuditedCount != 1 {
		_ = tx.Rollback()
		t.Fatalf("post-prune counts: current_epoch=%d (want 3), old_audited=%d (want 1)", curCount, oldAuditedCount)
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
		ID:   "fallback_kick",
	}); err != nil {
		_ = tx.Rollback()
		testutil.FailErr(t, "reserve pinned event", err)
	}
	// A completion still to be presented keeps the events of its task.
	seedWorkerJobTx(t, tx, "job-unpresented", "coord-1")
	unpresented, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "worker_finished", TaskID: "job-unpresented", SourceRecordID: "unpresented-1", TaskOutcome: "succeeded",
	})
	testutil.FailErr(t, "append unpresented completion", err)
	occ, claimID, err := questionledgers.TaskOccurrence(questionledgers.TaskPresentationWorkerTerminal, "job-unpresented")
	testutil.FailErr(t, "name unpresented completion", err)
	_, err = questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: claimID})
	testutil.FailErr(t, "reserve unpresented completion", err)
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
	var unpresentedStill int
	testutil.FailErr(t, "count unpresented completion", tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_log WHERE global_seq = ?`, unpresented.GlobalSeq).Scan(&unpresentedStill))
	if unpresentedStill != 1 {
		t.Fatal("the completion still to be presented was dropped by pruning")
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

	// Empty initial claimant ID is rejected (fail closed).
	if _, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbientPending,
		ID:   "",
	}); !errors.Is(err, questionledgers.ErrClaimantIDRequired) {
		t.Fatalf("empty initial claimant err = %v, want ErrClaimantIDRequired", err)
	}

	// Ambient pending reservation converts to host plan and suppresses ambient.
	res, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbientPending,
		ID:   "fallback_kick",
	})
	if err != nil || !res.Granted {
		t.Fatalf("ambient_pending reserve = (%+v, %v), want Granted=true", res, err)
	}
	planRes, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind:      questionledgers.ClaimantHostPlan,
		ID:        "promotion_pending",
		ReceiptID: "rcpt-plan-1",
	})
	if err != nil || !planRes.Granted || !planRes.SuppressedAmbient || planRes.ClaimGeneration <= res.ClaimGeneration {
		t.Fatalf("host_plan claim = (%+v, %v), want Granted=true SuppressedAmbient=true bumped generation", planRes, err)
	}
	// Stale acknowledgment from the pre-transfer ambient owner is rejected.
	if err := questionledgers.MarkPresentedTx(ctx, tx, res.ArbitrationID, res.Owner(), "rcpt-stale-ambient"); !errors.Is(err, questionledgers.ErrPresentationOwnershipLost) {
		t.Fatalf("stale pre-transfer ack err = %v, want ErrPresentationOwnershipLost", err)
	}
	if err := questionledgers.MarkPresentedTx(ctx, tx, planRes.ArbitrationID, planRes.Owner(), "rcpt-plan-1"); err != nil {
		testutil.FailErr(t, "mark presented", err)
	}

	// Second primary claim for the same destination is denied.
	dupRes, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
		ID:   "ambient-dup",
	})
	if err != nil || dupRes.Granted || dupRes.State != questionledgers.PresentationPresented {
		t.Fatalf("duplicate primary claim = (%+v, %v), want Granted=false State=presented", dupRes, err)
	}

	// Independent destination gets its own primary presentation.
	otherRes, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-2", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
		ID:   "ambient-coord-2",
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

func TestArbiterGuardedSameClaimantRecoverySingleAckAndSessionDeletion(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	seedWorkerJob(t, store, "job-rec", "coord-1", "worker-1")

	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)
	occ := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:job-rec"}

	// 1. Claimant reserves presentation, then crashes before MarkPresentedTx.
	first, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        "worker_outcome:job-rec",
		ReceiptID: "rcpt-initial",
	})
	testutil.FailErr(t, "initial reserve", err)
	if !first.Granted || first.Recovered {
		t.Fatalf("initial reserve = %+v, want Granted=true Recovered=false", first)
	}

	// 2. Different claimant is denied, empty claimant ID returns ErrClaimantIDRequired,
	// and a concurrent live callback without AllowRecovery is denied.
	other, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
		ID:   "other_claimant",
	})
	testutil.FailErr(t, "other claimant denied", err)
	if other.Granted {
		t.Fatalf("other claimant must not steal reservation: %+v", other)
	}
	if _, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
		ID:   "",
	}); !errors.Is(err, questionledgers.ErrClaimantIDRequired) {
		t.Fatalf("empty claimant ID err = %v, want ErrClaimantIDRequired", err)
	}
	concurrentLive, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        "worker_outcome:job-rec",
		ReceiptID: "rcpt-initial",
	})
	testutil.FailErr(t, "concurrent live callback denied", err)
	if concurrentLive.Granted {
		t.Fatalf("concurrent live callback without AllowRecovery must be denied: %+v", concurrentLive)
	}

	// 3. Recovery with a changed receipt is rejected; recovery with the matching
	// receipt bumps claim_generation and fences the stale first owner.
	if _, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind:          questionledgers.ClaimantAmbient,
		ID:            "worker_outcome:job-rec",
		ReceiptID:     "rcpt-changed-mismatch",
		AllowRecovery: true,
	}); !errors.Is(err, questionledgers.ErrPresentationReceiptMismatch) {
		t.Fatalf("changed receipt recovery err = %v, want ErrPresentationReceiptMismatch", err)
	}
	rec, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind:          questionledgers.ClaimantAmbient,
		ID:            "worker_outcome:job-rec",
		ReceiptID:     "rcpt-initial",
		AllowRecovery: true,
	})
	testutil.FailErr(t, "same-claimant recovery", err)
	if !rec.Granted || !rec.Recovered || rec.ArbitrationID != first.ArbitrationID || rec.ClaimGeneration != first.ClaimGeneration+1 {
		t.Fatalf("same-claimant recovery = %+v, want Granted=true Recovered=true bumped generation", rec)
	}
	if err := questionledgers.MarkPresentedTx(ctx, tx, first.ArbitrationID, first.Owner(), "rcpt-stale"); !errors.Is(err, questionledgers.ErrPresentationOwnershipLost) {
		t.Fatalf("stale pre-recovery ack err = %v, want ErrPresentationOwnershipLost", err)
	}

	// 4. Single acknowledgment: first MarkPresentedTx with current owner succeeds;
	// second returns ErrPresentationAlreadyAcknowledged and preserves the first receipt.
	testutil.FailErr(t, "first MarkPresentedTx", questionledgers.MarkPresentedTx(ctx, tx, rec.ArbitrationID, rec.Owner(), "rcpt-final-1"))
	err = questionledgers.MarkPresentedTx(ctx, tx, rec.ArbitrationID, rec.Owner(), "rcpt-overwrite-attempt")
	if !errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged) {
		t.Fatalf("second MarkPresentedTx err = %v, want ErrPresentationAlreadyAcknowledged", err)
	}
	if err := questionledgers.MarkPresentedTx(ctx, tx, "missing-arb-id", rec.Owner(), "rcpt"); !errors.Is(err, questionledgers.ErrArbitrationNotFound) {
		t.Fatalf("missing arbitration err = %v, want ErrArbitrationNotFound", err)
	}
	var storedReceipt string
	testutil.FailErr(t, "read stored receipt", tx.QueryRowContext(ctx,
		`SELECT receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`, rec.ArbitrationID).Scan(&storedReceipt))
	if storedReceipt != "rcpt-final-1" {
		t.Fatalf("stored receipt = %q, want rcpt-final-1", storedReceipt)
	}

	// 5. Durable admission recovery settles a reserved row without re-delivery.
	occDur := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "worker_terminal:job-durable"}
	durClaimant := questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        "worker_outcome:job-durable",
		ReceiptID: "rcpt-durable-1",
	}
	durRes, err := questionledgers.ArbitratePresentation(ctx, tx, occDur, "coord-1", durClaimant)
	testutil.FailErr(t, "reserve durable occ", err)
	if !durRes.Granted {
		t.Fatalf("durable reserve = %+v, want Granted=true", durRes)
	}
	confirmed, err := questionledgers.ConfirmDurableAdmissionTx(ctx, tx, occDur, "coord-1", durClaimant, "rcpt-durable-1")
	testutil.FailErr(t, "confirm durable admission", err)
	if !confirmed {
		t.Fatalf("ConfirmDurableAdmissionTx = false, want true")
	}
	var durState, durReceipt string
	testutil.FailErr(t, "read durable row", tx.QueryRowContext(ctx,
		`SELECT state, receipt_id FROM presentation_arbitrations WHERE arbitration_id = ?`, durRes.ArbitrationID).Scan(&durState, &durReceipt))
	if durState != string(questionledgers.PresentationPresented) || durReceipt != "rcpt-durable-1" {
		t.Fatalf("durable row = (%q, %q), want (presented, rcpt-durable-1)", durState, durReceipt)
	}

	// Same claimant retry AFTER acknowledgment is denied.
	afterAck, err := questionledgers.ArbitratePresentation(ctx, tx, occ, "coord-1", questionledgers.Claimant{
		Kind: questionledgers.ClaimantAmbient,
		ID:   "worker_outcome:job-rec",
	})
	testutil.FailErr(t, "retry after ack", err)
	if afterAck.Granted || afterAck.State != questionledgers.PresentationPresented {
		t.Fatalf("retry after ack = %+v, want Granted=false State=presented", afterAck)
	}

	// Record an event and reference match for coord-1, then delete coord-1 and
	// verify session deletion cascades arbiter rows and cleans orphaned events.
	_, err = questionledgers.RecordReferenceMatchTx(ctx, tx, questionledgers.ReferenceMatchInput{
		Occurrence:           occ,
		DestinationSessionID: "coord-1",
		WatchID:              "w-del-1",
		PresentationID:       rec.ArbitrationID,
	})
	testutil.FailErr(t, "record reference match", err)
	_, err = questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "notice",
		TaskID:         "job-rec",
		SourceRecordID: "notice-del-1",
	})
	testutil.FailErr(t, "append notice event", err)
	testutil.FailErr(t, "commit setup", tx.Commit())

	delTx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin delete tx", err)
	_, err = delTx.ExecContext(ctx, `DELETE FROM sessions WHERE id IN ('worker-1', 'coord-1')`)
	testutil.FailErr(t, "delete sessions", err)
	cleaned, err := questionledgers.CleanupOrphanedEventsTx(ctx, delTx)
	testutil.FailErr(t, "cleanup orphaned events", err)
	if cleaned != 1 {
		t.Fatalf("cleaned orphaned events = %d, want 1", cleaned)
	}
	for _, tbl := range []string{"presentation_arbitrations", "presentation_reference_matches", "event_log_audience", "event_log"} {
		var n int
		testutil.FailErr(t, "count "+tbl, delTx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n))
		if n != 0 {
			t.Fatalf("%s count after session deletion = %d, want 0", tbl, n)
		}
	}
	testutil.FailErr(t, "commit delete tx", delTx.Commit())
}

func TestLateScanAudienceBindingSeparateFromReplayDeduplication(t *testing.T) {
	ctx := context.Background()
	store := openLedgerTestDB(t)
	seedSession(t, store, "sess-a", "")
	seedSession(t, store, "sess-b", "")
	seedSession(t, store, "sess-unauth", "")
	seedScanBinding(t, store, "scan-late", "sess-a")

	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)

	// 1. Initial scan_finished records audience for sess-a only.
	ev1, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "scan_finished",
		TaskID:         "scan-late",
		SourceRecordID: "scan-late",
		TaskOutcome:    string(questionledgers.OutcomeSucceeded),
	})
	testutil.FailErr(t, "append scan_finished", err)
	if !ev1.Inserted || ev1.SessionSeqs["sess-a"] != 1 || ev1.SessionSeqs["sess-b"] != 0 {
		t.Fatalf("initial scan_finished = %+v", ev1)
	}

	// 2. Unauthorized session cannot attach via AttachScanAudienceTx.
	if _, err := questionledgers.AttachScanAudienceTx(ctx, tx, "scan-late", "sess-unauth"); err == nil {
		t.Fatal("AttachScanAudienceTx must refuse unbound session")
	}

	// 3. Bind sess-b in session_scan_bindings. Replay of AppendEventTx MUST NOT
	// widen audience (replay deduplication stays immutable).
	_, err = tx.ExecContext(ctx,
		`INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('sess-b', 'scan-late', ?)`,
		time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "bind sess-b to scan-late", err)

	replay, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "scan_finished",
		TaskID:         "scan-late",
		SourceRecordID: "scan-late",
		TaskOutcome:    string(questionledgers.OutcomeSucceeded),
	})
	testutil.FailErr(t, "replay AppendEventTx", err)
	if replay.Inserted || replay.SessionSeqs["sess-b"] != 0 {
		t.Fatalf("replay AppendEventTx must stay deduplicated without widening audience: %+v", replay)
	}

	// 4. Explicit authorized late scan audience binding attaches sess-b once.
	attached, err := questionledgers.AttachScanAudienceTx(ctx, tx, "scan-late", "sess-b")
	testutil.FailErr(t, "AttachScanAudienceTx sess-b", err)
	if !attached {
		t.Fatal("expected sess-b to be newly attached")
	}
	attachedAgain, err := questionledgers.AttachScanAudienceTx(ctx, tx, "scan-late", "sess-b")
	testutil.FailErr(t, "AttachScanAudienceTx idempotent", err)
	if attachedAgain {
		t.Fatal("second AttachScanAudienceTx must be idempotent no-op")
	}

	var bAud int
	testutil.FailErr(t, "count sess-b audience", tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM event_log_audience WHERE global_seq = ? AND session_id = 'sess-b'`,
		ev1.GlobalSeq).Scan(&bAud))
	if bAud != 1 {
		t.Fatalf("sess-b audience rows = %d, want 1", bAud)
	}
	testutil.FailErr(t, "commit", tx.Commit())
}

// A task can finish after pruning removed every event it started behind.
func TestTaskSettlesAfterItsStartingEventsArePruned(t *testing.T) {
	ctx := t.Context()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedWorkerJob(t, store, "job-1", "coord-1", "")
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	_, err = questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{Kind: "notice", TaskID: "job-1", SourceRecordID: "before"})
	testutil.FailErr(t, "append event", err)
	testutil.FailErr(t, "start task", questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-1"))
	_, err = tx.ExecContext(ctx, `DELETE FROM event_log_audience`)
	testutil.FailErr(t, "drop audiences", err)
	_, err = questionledgers.CleanupOrphanedEventsTx(ctx, tx)
	testutil.FailErr(t, "drop unread events", err)
	testutil.FailErr(t, "settle task", questionledgers.RecordTaskSettledTx(ctx, tx, "worker", "job-1"))
}

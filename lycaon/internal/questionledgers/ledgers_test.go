package questionledgers_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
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

func TestEventLogAuthoritativeAudienceGaplessSeqAndImmutableRetry(t *testing.T) {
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

	retry, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind:           "worker_finished",
		TaskID:         "job-a",
		Round:          1,
		SourceRecordID: "res-1",
		TaskOutcome:    "succeeded",
	})
	if err != nil {
		testutil.FailErr(t, "retry", err)
	}
	if retry.Inserted || retry.GlobalSeq != ev1.GlobalSeq || !maps.Equal(retry.SessionSeqs, ev1.SessionSeqs) {
		t.Fatalf("retry = %+v, want the first append %+v and nothing inserted", retry, ev1)
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}
}

func TestEpochResetLowerOpaqueIDReusedSeq(t *testing.T) {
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

// An event ends with the last session that may read it, in the transaction that
// deletes that session, and not before.
func TestAnEventEndsWithItsLastReader(t *testing.T) {
	ctx := t.Context()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	seedSession(t, store, "other", "")
	seedWorkerJob(t, store, "job-1", "coord-1", "worker-1")
	seedWorkerJob(t, store, "job-other", "other", "")

	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	for _, job := range []string{"job-1", "job-other"} {
		_, err = questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{Kind: "notice", TaskID: job, SourceRecordID: job})
		testutil.FailErr(t, "append the event of "+job, err)
	}
	for _, step := range []struct {
		deleted string
		left    int
	}{{"worker-1", 2}, {"coord-1", 1}, {"other", 0}} {
		_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, step.deleted)
		testutil.FailErr(t, "delete "+step.deleted, err)
		var left int
		testutil.FailErr(t, "count events", tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_log`).Scan(&left))
		if left != step.left {
			t.Fatalf("%d events after %s was deleted, want %d", left, step.deleted, step.left)
		}
	}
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

// A task can finish after the session whose events were the newest at its start
// is gone.
func TestATaskSettlesAfterTheEventsItStartedBehindAreGone(t *testing.T) {
	ctx := t.Context()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "other", "")
	seedWorkerJob(t, store, "job-1", "coord-1", "")
	seedWorkerJob(t, store, "job-other", "other", "")
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	_, err = questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{Kind: "notice", TaskID: "job-other", SourceRecordID: "before"})
	testutil.FailErr(t, "append event", err)
	testutil.FailErr(t, "start task", questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-1"))
	_, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'other'`)
	testutil.FailErr(t, "delete the other session", err)
	testutil.FailErr(t, "settle task", questionledgers.RecordTaskSettledTx(ctx, tx, "worker", "job-1"))
}

// A view that is added later, as an update with a new record kind adds one,
// gives every task the bounds that a view from the beginning gives it.
func TestALaterViewHasTheSameTaskBounds(t *testing.T) {
	ctx := t.Context()
	store := openLedgerTestDB(t)
	seedSession(t, store, "coord-1", "")
	seedWorkerJob(t, store, "job-1", "coord-1", "")
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()

	kinds := questionledgers.CatalogPermissionKinds()
	standing := strings.Join(kinds, ",")
	slices.Reverse(kinds)
	later := strings.Join(kinds, ",")
	if later == standing {
		t.Fatalf("one view for the kinds %q", standing)
	}
	events := 0
	event := func() error {
		events++
		_, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{Kind: "notice", TaskID: "job-1", SourceRecordID: strconv.Itoa(events)})
		return err
	}
	start := func() error { return questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-1") }
	settle := func() error { return questionledgers.RecordTaskSettledTx(ctx, tx, "worker", "job-1") }
	for i, step := range []struct {
		name string
		run  func() error
	}{
		{"event", event}, {"start", start}, {"event", event}, {"start again", start}, {"event", event},
		{"settle", settle}, {"event", event}, {"settle again", settle}, {"start after the end", start},
	} {
		testutil.FailErr(t, step.name, step.run())
		epoch, err := questionledgers.CurrentEpochTx(ctx, tx)
		testutil.FailErr(t, "epoch", err)
		read := func(basis string) string {
			bounds, recorded, err := questionledgers.ReadTaskBoundsTx(ctx, tx, "job-1", "coord-1", epoch, basis)
			testutil.FailErr(t, "read bounds", err)
			settled := "open"
			if bounds.Settled != nil {
				settled = strconv.FormatInt(*bounds.Settled, 10)
			}
			return fmt.Sprintf("recorded %t, %d to %s", recorded, bounds.Started, settled)
		}
		_, err = tx.ExecContext(ctx, `SAVEPOINT later_view`)
		testutil.FailErr(t, "savepoint", err)
		_, err = questionledgers.EnsureVisibilityBasisTx(ctx, tx, "coord-1", epoch, later)
		testutil.FailErr(t, "add view", err)
		if got, want := read(later), read(standing); got != want {
			t.Errorf("step %d, %s: a later view gives %s, the standing one %s", i, step.name, got, want)
		}
		_, err = tx.ExecContext(ctx, `ROLLBACK TO later_view`)
		testutil.FailErr(t, "forget view", err)
	}
}

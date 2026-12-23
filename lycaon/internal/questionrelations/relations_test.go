package questionrelations_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func openTestDB(t *testing.T) *db.Store {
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

func bindDoneScan(t *testing.T, store *db.Store, scanID, sessionID string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(t.Context(), `
		INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
		VALUES (?, '/tmp/s', '["security"]', 'complete', ?, ?)`, scanID, now, "rk-"+scanID)
	testutil.FailErr(t, "seed scan "+scanID, err)
	_, err = store.ExecContext(t.Context(), `
		INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, ?, ?)`, sessionID, scanID, now)
	testutil.FailErr(t, "bind scan "+scanID, err)
}

func idleGuards(idle, pendingInput bool) questionrelations.GuardFacts {
	return questionrelations.GuardFacts{
		WorkerCycleIsIdle: func(context.Context, *sql.Tx, string) (bool, error) {
			return idle, nil
		},
		HasPendingUserInput: func(context.Context, *sql.Tx, string) (bool, error) {
			return pendingInput, nil
		},
	}
}

func TestStatusMappingsAreTotalAndRejectUnknown(t *testing.T) {
	for _, job := range api.AllWorkerStatusValues() {
		results := []string{""}
		for _, result := range api.AllWorkerSummaryStatusValues() {
			results = append(results, string(result))
		}
		for _, result := range results {
			mapped, err := questionrelations.MapWorkerStatus(job, result)
			testutil.FailErr(t, string(job)+"/"+result, err)
			if (mapped.State == questionrelations.TaskDone) != job.IsTerminal() || (mapped.Outcome != "") != job.IsTerminal() {
				t.Fatalf("job %q with result %q = %+v", job, result, mapped)
			}
			if job.IsTerminal() && result != "" && mapped.SubState != result {
				t.Fatalf("job %q hides its declared result %q behind %q", job, result, mapped.SubState)
			}
		}
	}
	// Control: empty and unknown statuses must be refused (never invented).
	for _, bad := range [][2]string{{"", ""}, {"unknown_status", ""}, {"complete", "unknown_status"}} {
		if _, err := questionrelations.MapWorkerStatus(api.WorkerStatus(bad[0]), bad[1]); err == nil {
			t.Fatalf("MapWorkerStatus(%q, %q) succeeded, want error", bad[0], bad[1])
		}
	}

	scanStatuses := []api.CodeScanStatus{
		api.CodeScanStatusPending,
		api.CodeScanStatusRunning,
		api.CodeScanStatusComplete,
		api.CodeScanStatusFailed,
		api.CodeScanStatusTimedOut,
		api.CodeScanStatusCanceled,
		api.CodeScanStatusSuperseded,
	}
	seenScan := map[string]api.CodeScanStatus{}
	for _, st := range scanStatuses {
		mapped, err := questionrelations.MapScanStatus(st)
		if err != nil {
			t.Fatalf("unmapped CodeScanStatus %q: %v", st, err)
		}
		pair := string(mapped.State) + ":" + mapped.SubState
		if prev, dup := seenScan[pair]; dup {
			t.Fatalf("scan (state, sub_state) collision %q for %q and %q", pair, prev, st)
		}
		seenScan[pair] = st
		if mapped.State == questionrelations.TaskDone && mapped.Outcome == "" {
			t.Fatalf("terminal scan status %q has empty outcome", st)
		}
		if mapped.State != questionrelations.TaskDone && mapped.Outcome != "" {
			t.Fatalf("non-terminal scan status %q has outcome %q", st, mapped.Outcome)
		}
	}

	// Withdrawn/rejected/shelved promotions must map to void, never met.
	for _, tc := range []struct {
		merge, change string
		wantState     questionrelations.RequirementState
		wantReason    string
	}{
		{"pending", "", questionrelations.ReqOpen, "awaiting_promotion"},
		{"applying", "", questionrelations.ReqMet, "promoting"},
		{"rebasing", "", questionrelations.ReqMet, "promoting"},
		{"merged", "", questionrelations.ReqMet, "promoted"},
		{"rejected", "", questionrelations.ReqVoid, "rejected"},
		{"pending", "shelved", questionrelations.ReqVoid, "shelved"},
		{"aborted", "", questionrelations.ReqVoid, "withdrawn"},
		{"orphaned", "", questionrelations.ReqVoid, "withdrawn"},
	} {
		st, reason, ok := questionrelations.MapPromotionState(tc.merge, tc.change)
		if !ok || st != tc.wantState || reason != tc.wantReason {
			t.Fatalf("MapPromotionState(%q,%q) = (%q,%q,%v), want (%q,%q,true)",
				tc.merge, tc.change, st, reason, ok, tc.wantState, tc.wantReason)
		}
	}
}

func TestAggregatesPrecedenceAndIncompletePropagation(t *testing.T) {
	if r := questionrelations.AggregateRequirements(nil, "no_items", false); r.State != questionrelations.ReqOpen || r.Reason != "no_items" {
		t.Fatalf("empty aggregate = %+v, want open/no_items", r)
	}
	if r := questionrelations.AggregateRequirements([]questionrelations.RequirementState{questionrelations.ReqVoid, questionrelations.ReqVoid}, "no_items", false); r.State != questionrelations.ReqOpen || r.Reason != "no_items" {
		t.Fatalf("all-void aggregate = %+v, want open/no_items", r)
	}
	if r := questionrelations.AggregateRequirements([]questionrelations.RequirementState{questionrelations.ReqMet, questionrelations.ReqUnknown, questionrelations.ReqBlocked, questionrelations.ReqVoid}, "no_items", false); r.State != questionrelations.ReqBlocked || r.Reason != "child_blocked" {
		t.Fatalf("blocked+unknown aggregate = %+v, want blocked/child_blocked", r)
	}
	if r := questionrelations.AggregateRequirements([]questionrelations.RequirementState{questionrelations.ReqMet, questionrelations.ReqOpen, questionrelations.ReqUnknown}, "no_items", false); r.State != questionrelations.ReqUnknown || r.Reason != "child_unknown" {
		t.Fatalf("unknown+open aggregate = %+v, want unknown/child_unknown", r)
	}
	if r := questionrelations.AggregateRequirements([]questionrelations.RequirementState{questionrelations.ReqMet, questionrelations.ReqVoid}, "no_items", false); r.State != questionrelations.ReqMet || r.Reason != "" {
		t.Fatalf("met+void aggregate = %+v, want met/empty", r)
	}
	if r := questionrelations.AggregateRequirements([]questionrelations.RequirementState{questionrelations.ReqMet}, "no_items", true); !r.Incomplete || r.State == questionrelations.ReqMet {
		t.Fatalf("incomplete requirement aggregate = %+v, must be incomplete and not met", r)
	}
	if r := questionrelations.AggregateTasks([]questionrelations.TaskChild{{State: questionrelations.TaskDone, Outcome: questionrelations.OutcomeSucceeded}}, true); !r.Incomplete || r.State == questionrelations.TaskDone {
		t.Fatalf("incomplete task aggregate = %+v, must be incomplete and not done", r)
	}
	if r := questionrelations.AggregateTasks([]questionrelations.TaskChild{
		{State: questionrelations.TaskDone, Outcome: questionrelations.OutcomeSucceeded},
		{State: questionrelations.TaskDone, Outcome: questionrelations.OutcomeNotRun},
		{State: questionrelations.TaskDone, Outcome: questionrelations.OutcomePartial},
	}, false); r.State != questionrelations.TaskDone || r.Outcome != questionrelations.OutcomeNotRun {
		t.Fatalf("task aggregate = %+v, want done/not_run", r)
	}
}

func TestAlwaysPresentRequirementsGuardUnavailabilityAndPerSessionScans(t *testing.T) {
	ctx := context.Background()
	store := openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seedSession(t, store, "sess-a", "")
	seedSession(t, store, "sess-b", "")

	// Insert a running scan bound only to sess-b.
	if _, err := store.ExecContext(ctx, `
		INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
		VALUES ('scan-b', '/tmp/b', '["security"]', 'running', ?, 'rk-b')`, now); err != nil {
		testutil.FailErr(t, "seed scan", err)
	}
	if _, err := store.ExecContext(ctx, `
		INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('sess-b', 'scan-b', ?)`, now); err != nil {
		testutil.FailErr(t, "bind scan", err)
	}

	tx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Control: missing WorkerCycleIsIdle or HasPendingUserInput must fail with
	// ErrGuardUnavailable rather than fabricating met.
	missingRC := questionrelations.ReaderContext{
		Tx:    tx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-a"}},
	}
	if _, err := questionrelations.ReadRequirements(ctx, missingRC, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}}); !errors.Is(err, questionrelations.ErrGuardUnavailable) {
		t.Fatalf("missing WorkerCycleIsIdle err = %v, want ErrGuardUnavailable", err)
	}
	if _, err := questionrelations.ReadRequirements(ctx, missingRC, recordrelations.Request{Equal: map[string]any{"kind": "user_input"}}); !errors.Is(err, questionrelations.ErrGuardUnavailable) {
		t.Fatalf("missing HasPendingUserInput err = %v, want ErrGuardUnavailable", err)
	}

	rcA := questionrelations.ReaderContext{
		Tx:     tx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-a"}},
		Guards: idleGuards(true, false),
	}
	reqsA, err := questionrelations.ReadRequirements(ctx, rcA, recordrelations.Request{})
	if err != nil {
		testutil.FailErr(t, "read reqs A", err)
	}
	byKindA := map[string]recordrelations.RequirementsRow{}
	for _, r := range reqsA {
		byKindA[r.Kind] = r
	}
	if byKindA["workers_idle"].State != "met" || byKindA["scans_settled"].State != "met" || byKindA["user_input"].State != "met" {
		t.Fatalf("fresh sess-a always-present requirements = %+v, want all met", byKindA)
	}

	// Control: sess-b has a running scan so its scans_settled is open.
	rcB := questionrelations.ReaderContext{
		Tx:     tx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-b"}},
		Guards: idleGuards(true, false),
	}
	reqsB, err := questionrelations.ReadRequirements(ctx, rcB, recordrelations.Request{Equal: map[string]any{"kind": "scans_settled"}})
	if err != nil || len(reqsB) != 1 || reqsB[0].State != "open" {
		t.Fatalf("sess-b scans_settled = (%+v, %v), want single open row", reqsB, err)
	}
}

func TestReadEventsAndTaskWatermarksScopedToActiveEpoch(t *testing.T) {
	ctx := context.Background()
	store := openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	if _, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'complete', ?)`,
		testdbseed.DefaultProjectID, now); err != nil {
		testutil.FailErr(t, "seed job", err)
	}

	wtx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin write tx", err)
	}
	if _, err := questionledgers.ResetEpochTx(ctx, wtx, "zzzz-old-epoch"); err != nil {
		testutil.FailErr(t, "set old epoch", err)
	}
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind:           "worker_finished",
		TaskID:         "job-1",
		Round:          1,
		SourceRecordID: "res-old",
		TaskOutcome:    "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append old event", err)
	}
	newEpoch, err := questionledgers.ResetEpochTx(ctx, wtx, "0000-new-epoch")
	if err != nil {
		testutil.FailErr(t, "reset new epoch", err)
	}
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind:           "notice",
		TaskID:         "job-1",
		Round:          1,
		SourceRecordID: "notice-new",
	}); err != nil {
		testutil.FailErr(t, "append new event", err)
	}
	if err := wtx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}

	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	defer func() { _ = rtx.Rollback() }()

	rc := questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}
	// ReadEvents must return only the active visibility epoch (1 row, seq=1), never spanning old epoch.
	fullBasis, _ := questionledgers.CanonicalBasis(nil)
	wantVisEpoch := questionledgers.DeriveVisibilityEpoch(newEpoch, "coord-1", fullBasis)
	evs, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{})
	if err != nil {
		testutil.FailErr(t, "read events", err)
	}
	if len(evs) != 1 || evs[0].Epoch != wantVisEpoch || evs[0].Seq != 1 || evs[0].Kind != "notice" {
		t.Fatalf("ReadEvents = %+v, want 1 row in visible_epoch %q at seq=1", evs, wantVisEpoch)
	}
	// Explicit old epoch equality must intersect the active view (return 0 rows, never override visible_epoch).
	oldEvs, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"epoch": "zzzz-old-epoch"}})
	if err != nil || len(oldEvs) != 0 {
		t.Fatalf("ReadEvents(epoch=old) = (%+v, %v), want 0 rows (intersection with active view)", oldEvs, err)
	}
	// Unknown kind filter must be refused.
	if _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "unknown_kind"}}); err == nil {
		t.Fatal("ReadEvents accepted unknown kind filter, want error")
	}
	// Task watermarks must not pick up old-epoch events across reset.
	tasks, err := questionrelations.ReadTasks(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ReadTasks = (%+v, %v), want 1 task", tasks, err)
	}
	if tasks[0].StartedSeq != nil || tasks[0].SettledSeq != nil {
		t.Fatalf("bounds = (%v, %v), want none: the task finished before this epoch", tasks[0].StartedSeq, tasks[0].SettledSeq)
	}
}

func TestGrantFilteredEventsHaveNoHiddenGapsAndTaskWatermarksSurvivePruning(t *testing.T) {
	ctx := context.Background()
	store := openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	if _, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'complete', ?)`,
		testdbseed.DefaultProjectID, now); err != nil {
		testutil.FailErr(t, "seed job-1", err)
	}
	for _, sid := range []string{"scan-1", "scan-2"} {
		if _, err := store.ExecContext(ctx, `
			INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
			VALUES (?, '/tmp/s', '["security"]', 'complete', ?, ?)`, sid, now, "rk-"+sid); err != nil {
			testutil.FailErr(t, "seed scan", err)
		}
		if _, err := store.ExecContext(ctx, `
			INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('coord-1', ?, ?)`, sid, now); err != nil {
			testutil.FailErr(t, "bind scan", err)
		}
	}

	wtx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin write tx", err)
	}
	// 1. Unrelated event BEFORE job-1 starts (session-kind scan-1 -> seq 1).
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-1", SourceRecordID: "scan-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append scan-1", err)
	}
	// 2. Capture job-1 start watermark at actual start (started_seq = 1 under full grants).
	if err := questionledgers.RecordTaskStartedTx(ctx, wtx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record task start", err)
	}
	// 3. Unrelated event AFTER job-1 started and BEFORE job-1's first event (scan-2 -> seq 2).
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-2", SourceRecordID: "scan-2", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append scan-2", err)
	}
	// 4. First event of job-1 is completion itself (worker_finished -> seq 3) + result_published (seq 4),
	// then settle watermark ONCE after result_published!
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "worker_finished", TaskID: "job-1", Round: 1, SourceRecordID: "res-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append worker_finished", err)
	}
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "result_published", TaskID: "job-1", Round: 1, SourceRecordID: "res-1",
	}); err != nil {
		testutil.FailErr(t, "append result_published", err)
	}
	if err := questionledgers.RecordTaskSettledTx(ctx, wtx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record task settled", err)
	}
	// 5. Interleaved coordination notice (seq 5 under full grants), followed by a
	// duplicate RecordTaskSettledTx callback: settled_seq MUST remain 4 (write-once)!
	if _, err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "notice", TaskID: "job-1", Round: 1, SourceRecordID: "notice-1",
	}); err != nil {
		testutil.FailErr(t, "append notice-1", err)
	}
	if err := questionledgers.RecordTaskSettledTx(ctx, wtx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "duplicate record task settled", err)
	}
	if err := wtx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}

	// Read with ONLY SessionKind permitted (CoordinationKind withheld):
	// must see scan-1 (seq 1) and scan-2 (seq 2) with a DISTINCT opaque epoch
	// from full grants and ZERO hidden gaps or watermark leakage!
	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	sessionOnlyRC := questionrelations.ReaderContext{
		Tx: rtx,
		Reach: recordrelations.Reach{
			Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
			Topology: recordrelations.Topology{SessionID: "coord-1"},
		},
	}
	sessEvs, err := questionrelations.ReadEvents(ctx, sessionOnlyRC, recordrelations.Request{})
	if err != nil {
		testutil.FailErr(t, "read session-only events", err)
	}
	if len(sessEvs) != 2 || sessEvs[0].Seq != 1 || sessEvs[1].Seq != 2 {
		t.Fatalf("session-only events = %+v, want gapless seq [1, 2]", sessEvs)
	}

	// Under full grants, events.epoch MUST be distinct from session-only epoch
	// (preventing cursor confusion across grant narrowing/widening), and
	// ordinary query filtering (kind = 'notice') preserves stable seq (5).
	fullRC := questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}
	noticeEvs, err := questionrelations.ReadEvents(ctx, fullRC, recordrelations.Request{Equal: map[string]any{"kind": "notice"}})
	if err != nil || len(noticeEvs) != 1 || noticeEvs[0].Seq != 5 {
		t.Fatalf("filtered notice event = (%+v, %v), want stable seq=5", noticeEvs, err)
	}
	if noticeEvs[0].Epoch == sessEvs[0].Epoch {
		t.Fatalf("distinct visibility bases shared the same epoch %q; must have distinct opaque epochs", noticeEvs[0].Epoch)
	}

	// Task watermarks under full grants: started_seq = 1, settled_seq = 4
	// (includes result_published at seq=4, NOT overwritten to 5 by duplicate settle!).
	tasks, err := questionrelations.ReadTasks(ctx, fullRC, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 || tasks[0].StartedSeq == nil || *tasks[0].StartedSeq != 1 || tasks[0].SettledSeq == nil || *tasks[0].SettledSeq != 4 {
		t.Fatalf("job-1 watermarks = %+v, want started_seq=1 settled_seq=4", tasks)
	}
	_ = rtx.Rollback()

	// Prune settled events down to 1 row: job-1's durable watermarks (1, 4) must survive unchanged!
	ptx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin prune tx", err)
	}
	if _, err := questionledgers.PruneSettledEventsTx(ctx, ptx, "coord-1", questionledgers.RetentionOptions{Limit: 1}); err != nil {
		testutil.FailErr(t, "prune", err)
	}
	if err := ptx.Commit(); err != nil {
		testutil.FailErr(t, "commit prune", err)
	}

	rtx2, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx 2", err)
	}
	defer func() { _ = rtx2.Rollback() }()
	tasksAfterPrune, err := questionrelations.ReadTasks(ctx, questionrelations.ReaderContext{
		Tx:    rtx2,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasksAfterPrune) != 1 || tasksAfterPrune[0].StartedSeq == nil || *tasksAfterPrune[0].StartedSeq != 1 || tasksAfterPrune[0].SettledSeq == nil || *tasksAfterPrune[0].SettledSeq != 4 {
		t.Fatalf("job-1 watermarks after prune = %+v, want unchanged started_seq=1 settled_seq=4", tasksAfterPrune)
	}
}

func TestElapsedAndCalendarTimeRelations(t *testing.T) {
	base := time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC)

	oneShot := questionrelations.ReadElapsed(questionrelations.ReaderContext{Now: func() time.Time { return base }})
	if len(oneShot) != 1 || oneShot[0].Ms != 0 {
		t.Fatalf("one-shot elapsed = %+v, want [{Ms:0}]", oneShot)
	}
	sub := questionrelations.ReadElapsed(questionrelations.ReaderContext{
		Now:          func() time.Time { return base.Add(1500 * time.Millisecond) },
		ElapsedSince: base,
	})
	if len(sub) != 1 || sub[0].Ms != 1500 {
		t.Fatalf("subscription elapsed = %+v, want [{Ms:1500}]", sub)
	}

	badShapes := []questionrelations.CalendarQueryShape{
		{Mode: "change", Times: []string{"09:00"}},
		{Mode: "occurrence", TimeHasRange: true, Times: []string{"09:00"}},
		{Mode: "occurrence", TimeUnconstrained: true},
		{Mode: "occurrence", Zones: []string{"UTC", "Europe/Berlin"}, Times: []string{"09:00"}},
		{Mode: "occurrence", Times: []string{"01:00", "02:00", "03:00", "04:00", "05:00", "06:00", "07:00", "08:00", "09:00"}},
	}
	for i, s := range badShapes {
		_, _, _, err := questionrelations.ValidateCalendarShape(s, "UTC")
		var ref *questionrelations.CalendarRefusalError
		if !errors.As(err, &ref) || ref.Reason != questionrelations.RefusalTimeShape {
			t.Fatalf("badShapes[%d] err = %v, want time_shape refusal", i, err)
		}
	}
	if _, _, _, err := questionrelations.ValidateCalendarShape(questionrelations.CalendarQueryShape{
		Mode:  "occurrence",
		Times: []string{"01:00", "02:00", "03:00", "04:00", "05:00", "06:00", "07:00", "08:00"},
	}, "UTC"); err != nil {
		t.Fatalf("8 time literals should be admitted, got %v", err)
	}

	gapRows, err := questionrelations.GenerateCalendarOccurrences(questionrelations.CalendarQueryShape{
		Mode:  "occurrence",
		Zones: []string{"America/New_York"},
		Times: []string{"02:15", "02:45"},
		DateFilter: func(d string) bool {
			return d == "2026-03-08"
		},
	}, "UTC", time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC), time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC), 5)
	if err != nil {
		testutil.FailErr(t, "generate spring-forward gap", err)
	}
	if len(gapRows) != 1 || gapRows[0].Row.Time != "02:45" || gapRows[0].DueAt != time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC) {
		t.Fatalf("spring-forward coalesced row = %+v, want single 02:45 due at 2026-03-08T07:00:00Z", gapRows)
	}

	fallRows, err := questionrelations.GenerateCalendarOccurrences(questionrelations.CalendarQueryShape{
		Mode:  "occurrence",
		Zones: []string{"America/New_York"},
		Times: []string{"01:30"},
		DateFilter: func(d string) bool {
			return d == "2026-11-01"
		},
	}, "UTC", time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC), time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC), 5)
	if err != nil {
		testutil.FailErr(t, "generate fall-back", err)
	}
	if len(fallRows) != 1 || fallRows[0].DueAt != time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC) {
		t.Fatalf("fall-back row = %+v, want single fire at first instance 2026-11-01T05:30:00Z", fallRows)
	}
}

func TestCatalogExcludesInternalReadersAndTracksAccounting(t *testing.T) {
	for _, internal := range []string{"event_log", "worker_decision_log", "worker_results", "worker_result_dispositions", "presentation_arbitrations"} {
		if _, ok := recordrelations.Lookup(internal); ok {
			t.Fatalf("internal reader %q must not appear in agent-public recordrelations catalog", internal)
		}
	}
	for _, pub := range []string{"tasks", "events", "requirements", "worker_details", "scan_details", "decision_details", "elapsed", "calendar"} {
		if _, ok := recordrelations.Lookup(pub); !ok {
			t.Fatalf("expected public relation %q in recordrelations catalog", pub)
		}
	}
	if !questionrelations.TaskKindHasAccounting("worker") {
		t.Fatal("worker task kind must declare accounting source")
	}
	if questionrelations.TaskKindHasAccounting("scan") {
		t.Fatal("scan task kind must not declare accounting source")
	}
}

func TestDecisionRequirementVisibilityAndClearing(t *testing.T) {
	ctx := context.Background()
	store := openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	seedSession(t, store, "worker-2", "coord-1")
	if _, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'waiting', ?)`,
		testdbseed.DefaultProjectID, now); err != nil {
		testutil.FailErr(t, "seed job", err)
	}

	wtx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin write tx", err)
	}
	decID, err := questionledgers.RecordDecisionOpenedTx(ctx, wtx, questionledgers.DecisionOpenInput{
		ParentSessionID: "coord-1",
		ChildSessionID:  "worker-1",
		JobID:           "job-1",
		Question:        "Choose option",
		Options:         []string{"A", "B"},
		BlockerClass:    "decision",
	})
	if err != nil {
		testutil.FailErr(t, "open decision", err)
	}
	if err := wtx.Commit(); err != nil {
		testutil.FailErr(t, "commit open", err)
	}

	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	coordReqs, err := questionrelations.ReadRequirements(ctx, questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "decision"}})
	if err != nil || len(coordReqs) != 1 || coordReqs[0].Id != decID || coordReqs[0].State != "open" {
		t.Fatalf("coord decision reqs = (%+v, %v), want 1 open row %s", coordReqs, err, decID)
	}
	w2Reqs, err := questionrelations.ReadRequirements(ctx, questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "worker-2", IsWorker: true}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "decision"}})
	if err != nil || len(w2Reqs) != 0 {
		t.Fatalf("worker-2 decision reqs = (%+v, %v), want 0", w2Reqs, err)
	}
	_ = rtx.Rollback()

	ctxTx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin clear tx", err)
	}
	if err := questionledgers.ClearOpenDecisionsForChildTx(ctx, ctxTx, "worker-1", time.Now().UTC()); err != nil {
		testutil.FailErr(t, "clear decision", err)
	}
	if err := ctxTx.Commit(); err != nil {
		testutil.FailErr(t, "commit clear", err)
	}
	rtx2, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx 2", err)
	}
	defer func() { _ = rtx2.Rollback() }()
	afterReqs, err := questionrelations.ReadRequirements(ctx, questionrelations.ReaderContext{
		Tx:    rtx2,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "decision"}})
	if err != nil || len(afterReqs) != 1 || afterReqs[0].State != "void" || afterReqs[0].Reason == nil || *afterReqs[0].Reason != "cleared" {
		t.Fatalf("cleared decision reqs = (%+v, %v), want void/cleared", afterReqs, err)
	}
}

// TestRestrictedBasisStableAcrossKindFilterPruningAndRestart verifies that on a
// restricted permission basis (coordination only, without any fixture
// pre-materialization), two distinct allowed kinds interleaved with withheld
// session events produce one stable visible sequence before ordinary SQL kind
// filtering, and that seq, visible_epoch, and task watermarks survive pruning
// and fresh read transactions.
func TestRestrictedBasisStableAcrossKindFilterPruningAndRestart(t *testing.T) {
	ctx := t.Context()
	store := openTestDB(t)

	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', 'complete', 'p', 'b', ?)`,
		testdbseed.DefaultProjectID, now,
	)
	if err != nil {
		testutil.FailErr(t, "insert job-1", err)
	}

	bindDoneScan(t, store, "scan-pre", "coord-1")
	bindDoneScan(t, store, "scan-mid", "coord-1")

	// Production AppendEventTx + RecordTaskStartedTx / RecordTaskSettledTx only;
	// zero manual EnsureVisibilityBasisTx pre-materialization.
	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin write tx", err)
	}
	// Withheld session event before task start.
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-pre", SourceRecordID: "scan-pre", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append withheld scan 1", err)
	}
	// Allowed coordination kind #1 before task start.
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "notice", TaskID: "job-1", SourceRecordID: "notice-pre",
	}); err != nil {
		testutil.FailErr(t, "append notice-pre", err)
	}
	// Task starts after 1 coordination event (and 1 withheld session event).
	if err := questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record start", err)
	}
	// Interleaved withheld session event.
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-mid", SourceRecordID: "scan-mid", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append withheld scan 2", err)
	}
	// Allowed coordination kind #2 (worker_finished) and kind #3 (result_published).
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "worker_finished", TaskID: "job-1", SourceRecordID: "job-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append worker_finished", err)
	}
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "result_published", TaskID: "job-1", SourceRecordID: "res-1",
	}); err != nil {
		testutil.FailErr(t, "append result_published", err)
	}
	if err := questionledgers.RecordTaskSettledTx(ctx, tx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record settle", err)
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit writes", err)
	}

	// Restricted reader: coordination only (session withheld).
	restrictedReach := recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
	}

	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	rc := questionrelations.ReaderContext{Tx: rtx, Reach: restrictedReach}

	// Unfiltered restricted read: seq = 1 (notice), 2 (worker_finished), 3 (result_published).
	allEvs, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{})
	if err != nil || len(allEvs) != 3 {
		t.Fatalf("restricted unfiltered = (%+v, %v), want 3 rows", allEvs, err)
	}
	if allEvs[0].Seq != 1 || allEvs[0].Kind != "notice" ||
		allEvs[1].Seq != 2 || allEvs[1].Kind != "worker_finished" ||
		allEvs[2].Seq != 3 || allEvs[2].Kind != "result_published" {
		t.Fatalf("restricted unfiltered seqs = %+v, want [1:notice 2:worker_finished 3:result_published]", allEvs)
	}
	visEpoch := allEvs[0].Epoch

	// Filtered by WHERE kind = 'result_published' MUST preserve seq=3 (NOT renumber to 1!).
	resEvs, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{
		Equal: map[string]any{"kind": "result_published"},
	})
	if err != nil || len(resEvs) != 1 || resEvs[0].Seq != 3 || resEvs[0].Epoch != visEpoch {
		t.Fatalf("filtered result_published = (%+v, %v), want single row seq=3 epoch=%s", resEvs, err, visEpoch)
	}

	// Task watermarks on restricted basis: started_seq=1, settled_seq=3.
	tasks, err := questionrelations.ReadTasks(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 || tasks[0].StartedSeq == nil || *tasks[0].StartedSeq != 1 || tasks[0].SettledSeq == nil || *tasks[0].SettledSeq != 3 {
		t.Fatalf("restricted tasks = (%+v, %v), want started_seq=1 settled_seq=3", tasks, err)
	}
	_ = rtx.Rollback()

	// Prune settled events down to 2 rows (deletes notice at seq=1).
	ptx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin prune tx", err)
	}
	if _, err := questionledgers.PruneSettledEventsTx(ctx, ptx, "coord-1", questionledgers.RetentionOptions{Limit: 2}); err != nil {
		testutil.FailErr(t, "prune", err)
	}
	if err := ptx.Commit(); err != nil {
		testutil.FailErr(t, "commit prune", err)
	}

	// Fresh read tx (simulating restart) after pruning: surviving events keep
	// exact seq=2, 3 and same visible_epoch, and task watermarks stay (1, 3).
	rtx2, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin post-prune read tx", err)
	}
	defer func() { _ = rtx2.Rollback() }()
	rc2 := questionrelations.ReaderContext{Tx: rtx2, Reach: restrictedReach}

	afterEvs, err := questionrelations.ReadEvents(ctx, rc2, recordrelations.Request{})
	if err != nil || len(afterEvs) == 0 {
		t.Fatalf("post-prune restricted events = (%+v, %v)", afterEvs, err)
	}
	last := afterEvs[len(afterEvs)-1]
	if last.Kind != "result_published" || last.Seq != 3 || last.Epoch != visEpoch {
		t.Fatalf("post-prune last event = %+v, want result_published seq=3 epoch=%s", last, visEpoch)
	}
	afterTasks, err := questionrelations.ReadTasks(ctx, rc2, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(afterTasks) != 1 || afterTasks[0].StartedSeq == nil || *afterTasks[0].StartedSeq != 1 || afterTasks[0].SettledSeq == nil || *afterTasks[0].SettledSeq != 3 {
		t.Fatalf("post-prune restricted tasks = (%+v, %v), want unchanged started_seq=1 settled_seq=3", afterTasks, err)
	}
}

// TestLateChildBindingCapturesTrueStartBoundary verifies that when a worker job
// starts without a child session, unrelated visible activity occurs in the
// child session, and then the child is bound late via RecordTaskStartedTx, the
// child's started_seq reflects its true binding boundary rather than 0.
func TestLateChildBindingCapturesTrueStartBoundary(t *testing.T) {
	ctx := t.Context()
	store := openTestDB(t)

	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-reused", "coord-1")
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// Job starts BEFORE child_session_id is bound.
	_, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-late', ?, 'coord-1', NULL, 'implementer', 'running', 'p', 'b', ?)`,
		testdbseed.DefaultProjectID, now,
	)
	if err != nil {
		testutil.FailErr(t, "insert job-late", err)
	}
	bindDoneScan(t, store, "scan-1", "worker-reused")
	bindDoneScan(t, store, "scan-2", "worker-reused")

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin tx", err)
	}
	// Initial start records parent watermark only (started_seq = 0).
	if err := questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-late"); err != nil {
		testutil.FailErr(t, "record initial start", err)
	}
	// Two unrelated visible events occur in worker-reused BEFORE it is bound to job-late.
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-1", SourceRecordID: "scan-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append prior child event 1", err)
	}
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-2", SourceRecordID: "scan-2", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append prior child event 2", err)
	}
	// Late child binding updates worker_jobs.child_session_id and calls RecordTaskStartedTx.
	if _, err := tx.ExecContext(ctx, `UPDATE worker_jobs SET child_session_id = 'worker-reused' WHERE id = 'job-late'`); err != nil {
		testutil.FailErr(t, "bind child", err)
	}
	if err := questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-late"); err != nil {
		testutil.FailErr(t, "record late child start", err)
	}
	// Job finishes and settles.
	if _, err := tx.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = 'job-late'`); err != nil {
		testutil.FailErr(t, "complete job-late", err)
	}
	if _, err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "worker_finished", TaskID: "job-late", SourceRecordID: "job-late", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append worker_finished", err)
	}
	if err := questionledgers.RecordTaskSettledTx(ctx, tx, "worker", "job-late"); err != nil {
		testutil.FailErr(t, "record settle", err)
	}
	if err := tx.Commit(); err != nil {
		testutil.FailErr(t, "commit", err)
	}

	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	defer func() { _ = rtx.Rollback() }()

	// Parent sees started_seq=0, settled_seq=1 (its original start boundary preserved).
	parentTasks, err := questionrelations.ReadTasks(ctx, questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(parentTasks) != 1 || parentTasks[0].StartedSeq == nil || *parentTasks[0].StartedSeq != 0 || parentTasks[0].SettledSeq == nil || *parentTasks[0].SettledSeq != 1 {
		t.Fatalf("parent tasks = (%+v, %v), want started_seq=0 settled_seq=1", parentTasks, err)
	}

	// Late-bound child sees started_seq=2 (its true boundary after 2 prior events, NOT 0!) and settled_seq=3.
	childTasks, err := questionrelations.ReadTasks(ctx, questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "worker-reused", IsWorker: true}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(childTasks) != 1 || childTasks[0].StartedSeq == nil || *childTasks[0].StartedSeq != 2 || childTasks[0].SettledSeq == nil || *childTasks[0].SettledSeq != 3 {
		t.Fatalf("late child tasks = (%+v, %v), want started_seq=2 settled_seq=3", childTasks, err)
	}
}

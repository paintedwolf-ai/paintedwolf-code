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
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), ?, ?, 'build', 'idle', ?, ?, ?, 'agent')`,
		sessionID, testdbseed.DefaultProjectID, parentID, parentID, now, now, now,
	)
	if err != nil {
		testutil.FailErr(t, "seed child session", err)
	}
}

func idleGuards(idle, pendingInput bool) questionrelations.GuardFacts {
	return questionrelations.GuardFacts{
		WorkerCycleIsIdle: func(context.Context, *sql.Tx, string) (bool, error) {
			return idle, nil
		},
		HasPendingUserInput: func(context.Context, string) (bool, error) {
			return pendingInput, nil
		},
	}
}

func TestKindMappingsExhaustiveInjectiveAndRejectUnknown(t *testing.T) {
	seenWorker := map[string]string{}
	for _, st := range api.AllWorkerSummaryStatusValues() {
		mapped, err := questionrelations.MapWorkerStatus(string(st))
		if err != nil {
			t.Fatalf("unmapped WorkerSummaryStatus %q: %v", st, err)
		}
		pair := string(mapped.State) + ":" + mapped.SubState
		if prev, dup := seenWorker[pair]; dup {
			t.Fatalf("worker (state, sub_state) collision %q for %q and %q", pair, prev, st)
		}
		seenWorker[pair] = string(st)
		if mapped.State == questionrelations.TaskDone && mapped.Outcome == "" {
			t.Fatalf("terminal worker status %q has empty outcome", st)
		}
		if mapped.State != questionrelations.TaskDone && mapped.Outcome != "" {
			t.Fatalf("non-terminal worker status %q has outcome %q", st, mapped.Outcome)
		}
	}
	// Control: empty and unknown statuses must be refused (never invented).
	for _, bad := range []string{"", "unknown_status"} {
		if _, err := questionrelations.MapWorkerStatus(bad); err == nil {
			t.Fatalf("MapWorkerStatus(%q) succeeded, want error", bad)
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
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'completed', ?)`,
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
	// ReadEvents must return only the active epoch (1 row, seq=1), never spanning old epoch.
	evs, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{})
	if err != nil {
		testutil.FailErr(t, "read events", err)
	}
	if len(evs) != 1 || evs[0].Epoch != newEpoch || evs[0].Seq != 1 || evs[0].Kind != "notice" {
		t.Fatalf("ReadEvents = %+v, want 1 row in %q at seq=1", evs, newEpoch)
	}
	// Unknown kind filter must be refused.
	if _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "unknown_kind"}}); err == nil {
		t.Fatal("ReadEvents accepted unknown kind filter, want error")
	}
	// Task watermarks must not pick up old-epoch worker_finished as settled_seq.
	tasks, err := questionrelations.ReadTasks(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ReadTasks = (%+v, %v), want 1 task", tasks, err)
	}
	if tasks[0].StartedSeq != 1 || tasks[0].SettledSeq != nil {
		t.Fatalf("task watermarks = (started=%d, settled=%v), want started=1 settled=nil (no cross-epoch bound)", tasks[0].StartedSeq, tasks[0].SettledSeq)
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
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'needs_decision', ?)`,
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

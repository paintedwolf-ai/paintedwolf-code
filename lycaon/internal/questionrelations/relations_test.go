package questionrelations_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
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

// settledGuards answers for tasks whose workers all stop at their result.
func settledGuards() questionrelations.GuardFacts {
	return questionrelations.GuardFacts{ResultCarriesOn: func(_ context.Context, _ *sql.Tx, jobIDs []string) (map[string]bool, error) {
		out := make(map[string]bool, len(jobIDs))
		for _, id := range jobIDs {
			out[id] = false
		}
		return out, nil
	}}
}

func TestStatusMappingsAreTotalAndRejectUnknown(t *testing.T) {
	for _, job := range api.AllWorkerStatusValues() {
		results := []string{""}
		for _, result := range api.AllWorkerSummaryStatusValues() {
			results = append(results, string(result))
		}
		for _, result := range results {
			mapped, err := questionledgers.MapWorkerStatus(job, result)
			testutil.FailErr(t, string(job)+"/"+result, err)
			if (mapped.State == questionledgers.TaskDone) != job.IsTerminal() || (mapped.Outcome != "") != job.IsTerminal() {
				t.Fatalf("job %q with result %q = %+v", job, result, mapped)
			}
			if job.IsTerminal() && result != "" && mapped.SubState != result {
				t.Fatalf("job %q hides its declared result %q behind %q", job, result, mapped.SubState)
			}
		}
	}
	for _, bad := range [][2]string{{"", ""}, {"unknown_status", ""}, {"complete", "unknown_status"}} {
		if _, err := questionledgers.MapWorkerStatus(api.WorkerStatus(bad[0]), bad[1]); err == nil {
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
		mapped, err := questionledgers.MapScanStatus(st)
		if err != nil {
			t.Fatalf("unmapped CodeScanStatus %q: %v", st, err)
		}
		pair := string(mapped.State) + ":" + mapped.SubState
		if prev, dup := seenScan[pair]; dup {
			t.Fatalf("scan (state, sub_state) collision %q for %q and %q", pair, prev, st)
		}
		seenScan[pair] = st
		if mapped.State == questionledgers.TaskDone && mapped.Outcome == "" {
			t.Fatalf("terminal scan status %q has empty outcome", st)
		}
		if mapped.State != questionledgers.TaskDone && mapped.Outcome != "" {
			t.Fatalf("non-terminal scan status %q has outcome %q", st, mapped.Outcome)
		}
	}

	// Withdrawn/rejected/shelved promotions must map to void, never met.
	for _, tc := range []struct {
		merge, change string
		wantState     questionledgers.RequirementState
		wantReason    string
	}{
		{"", "", "", ""},
		{"pending", "", questionledgers.ReqOpen, "awaiting_promotion"},
		{"applying", "", questionledgers.ReqOpen, "promoting"},
		{"rebasing", "", questionledgers.ReqOpen, "promoting"},
		{"merged", "", questionledgers.ReqMet, "promoted"},
		{"rejected", "", questionledgers.ReqVoid, "rejected"},
		{"pending", "shelved", questionledgers.ReqVoid, "shelved"},
		{"aborted", "", questionledgers.ReqVoid, "withdrawn"},
		{"orphaned", "", questionledgers.ReqVoid, "withdrawn"},
	} {
		st, reason, err := questionledgers.MapPromotionState(tc.merge, tc.change)
		if err != nil || st != tc.wantState || reason != tc.wantReason {
			t.Fatalf("MapPromotionState(%q,%q) = (%q,%q,%v), want (%q,%q)",
				tc.merge, tc.change, st, reason, err, tc.wantState, tc.wantReason)
		}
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

	// Without the host's answer nothing is reported as met.
	missingRC := questionrelations.ReaderContext{
		Tx:    tx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-a"}},
	}
	if _, _, err := questionrelations.ReadRequirements(ctx, missingRC, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}}); !errors.Is(err, questionrelations.ErrGuardUnavailable) {
		t.Fatalf("missing WorkerCycleIsIdle err = %v, want ErrGuardUnavailable", err)
	}
	if _, _, err := questionrelations.ReadRequirements(ctx, missingRC, recordrelations.Request{Equal: map[string]any{"kind": "user_input"}}); !errors.Is(err, questionrelations.ErrGuardUnavailable) {
		t.Fatalf("missing HasPendingUserInput err = %v, want ErrGuardUnavailable", err)
	}

	rcA := questionrelations.ReaderContext{
		Tx:     tx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-a"}},
		Guards: idleGuards(true, false),
	}
	reqsA, _, err := questionrelations.ReadRequirements(ctx, rcA, recordrelations.Request{})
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

	// The running scan belongs to sess-b only.
	rcB := questionrelations.ReaderContext{
		Tx:     tx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-b"}},
		Guards: idleGuards(true, false),
	}
	reqsB, _, err := questionrelations.ReadRequirements(ctx, rcB, recordrelations.Request{Equal: map[string]any{"kind": "scans_settled"}})
	if err != nil || len(reqsB) != 1 || reqsB[0].State != "open" {
		t.Fatalf("sess-b scans_settled = (%+v, %v), want single open row", reqsB, err)
	}
}

func TestReadEventsKeepsToTheReadersEpoch(t *testing.T) {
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
	epoch, err := questionledgers.CurrentEpochTx(ctx, wtx)
	testutil.FailErr(t, "read the epoch of the store", err)
	if err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind:           "notice",
		TaskID:         "job-1",
		Round:          1,
		SourceRecordID: "notice-1",
	}); err != nil {
		testutil.FailErr(t, "append notice", err)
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
		Tx:     rtx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
		Guards: settledGuards(),
	}
	// ReadEvents returns the reader's own epoch and numbering, not those of the store.
	fullBasis, _ := questionledgers.CanonicalBasis(nil)
	wantVisEpoch, stored, err := questionledgers.LookupVisibilityBasisTx(ctx, rtx, "coord-1", epoch, fullBasis)
	testutil.FailErr(t, "read the epoch of the reader's view", err)
	if !stored || wantVisEpoch == epoch {
		t.Fatalf("view epoch = %q (stored %v), want one of its own", wantVisEpoch, stored)
	}
	evs, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{})
	if err != nil {
		testutil.FailErr(t, "read events", err)
	}
	if len(evs) != 1 || evs[0].Epoch != wantVisEpoch || evs[0].Seq != 1 || evs[0].Kind != "notice" {
		t.Fatalf("ReadEvents = %+v, want 1 row in visible_epoch %q at seq=1", evs, wantVisEpoch)
	}
	// The epoch a row names selects that row again.
	same, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"epoch": evs[0].Epoch}})
	if err != nil || len(same) != 1 {
		t.Fatalf("events of the epoch the reader was given = (%+v, %v), want that event", same, err)
	}
	// Asking for another epoch narrows the view and never replaces it.
	other, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"epoch": epoch}})
	if err != nil || len(other) != 0 {
		t.Fatalf("events of the store's own epoch = (%+v, %v), want none", other, err)
	}
	// SQLite passes on the values of a joined column too, so a value that no
	// event has selects nothing.
	none, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(none) != 0 {
		t.Fatalf("events of a kind that does not exist = (%+v, %v), want none", none, err)
	}
	// A notice neither starts nor settles a task.
	tasks, _, err := questionrelations.ReadTasks(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ReadTasks = (%+v, %v), want 1 task", tasks, err)
	}
	if tasks[0].StartedSeq != nil || tasks[0].SettledSeq != nil {
		t.Fatalf("bounds = (%v, %v), want none: no event started or settled the task", tasks[0].StartedSeq, tasks[0].SettledSeq)
	}
}

func TestGrantFilteredEventsHaveNoHiddenGapsAndTaskWatermarksSettleOnce(t *testing.T) {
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
	// One scan finishes before job-1 starts and one while it runs.
	if err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-1", SourceRecordID: "scan-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append scan-1", err)
	}
	if err := questionledgers.RecordTaskStartedTx(ctx, wtx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record task start", err)
	}
	if err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-2", SourceRecordID: "scan-2", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append scan-2", err)
	}
	if err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "worker_finished", TaskID: "job-1", Round: 1, SourceRecordID: "res-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append worker_finished", err)
	}
	if err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
		Kind: "result_published", TaskID: "job-1", Round: 1, SourceRecordID: "res-1",
	}); err != nil {
		testutil.FailErr(t, "append result_published", err)
	}
	if err := questionledgers.RecordTaskSettledTx(ctx, wtx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record task settled", err)
	}
	// Settling again after a later notice does not move the job's end.
	if err := questionledgers.AppendEventTx(ctx, wtx, questionledgers.EventInput{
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

	// A reader of scans alone counts only scans.
	rtx, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin read tx", err)
	}
	defer func() { _ = rtx.Rollback() }()
	sessionOnlyRC := questionrelations.ReaderContext{
		Tx: rtx,
		Reach: recordrelations.Reach{
			Kinds:    map[recordrelations.Kind]bool{recordrelations.SessionKind: true},
			Topology: recordrelations.Topology{SessionID: "coord-1"},
		},
	}
	sessEvs, _, err := questionrelations.ReadEvents(ctx, sessionOnlyRC, recordrelations.Request{})
	if err != nil {
		testutil.FailErr(t, "read session-only events", err)
	}
	if len(sessEvs) != 2 || sessEvs[0].Seq != 1 || sessEvs[1].Seq != 2 {
		t.Fatalf("session-only events = %+v, want gapless seq [1, 2]", sessEvs)
	}

	// A filter keeps the numbers.
	fullRC := questionrelations.ReaderContext{
		Tx:     rtx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
		Guards: settledGuards(),
	}
	noticeEvs, _, err := questionrelations.ReadEvents(ctx, fullRC, recordrelations.Request{Equal: map[string]any{"kind": "notice"}})
	if err != nil || len(noticeEvs) != 1 || noticeEvs[0].Seq != 5 {
		t.Fatalf("filtered notice event = (%+v, %v), want stable seq=5", noticeEvs, err)
	}
	// Rights that show no scan are another view with another epoch.
	coordOnlyRC := fullRC
	coordOnlyRC.Reach.Kinds = map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	coordEvs, _, err := questionrelations.ReadEvents(ctx, coordOnlyRC, recordrelations.Request{Equal: map[string]any{"kind": "notice"}})
	if err != nil || len(coordEvs) != 1 || coordEvs[0].Seq != 3 || coordEvs[0].Epoch == noticeEvs[0].Epoch {
		t.Fatalf("the notice without scans = (%+v, %v), want seq=3 in an epoch other than %q", coordEvs, err, noticeEvs[0].Epoch)
	}

	tasks, _, err := questionrelations.ReadTasks(ctx, fullRC, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 || tasks[0].StartedSeq == nil || *tasks[0].StartedSeq != 1 || tasks[0].SettledSeq == nil || *tasks[0].SettledSeq != 4 {
		t.Fatalf("job-1 watermarks = %+v, want started_seq=1 settled_seq=4", tasks)
	}

	// Whether a finished worker carries on is the host's to say. Without its
	// answer the row is refused instead of saying no.
	for name, guards := range map[string]questionrelations.GuardFacts{
		"no fact": {},
		"a failed read": {ResultCarriesOn: func(context.Context, *sql.Tx, []string) (map[string]bool, error) {
			return nil, sql.ErrConnDone
		}},
	} {
		rc := fullRC
		rc.Guards = guards
		if rows, _, err := questionrelations.ReadTasks(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}}); err == nil {
			t.Fatalf("%s: finished worker = %+v, want an error", name, rows)
		}
	}
	// A job whose own records cannot say is named as missing from the answer.
	unreadable := fullRC
	unreadable.Guards = questionrelations.GuardFacts{ResultCarriesOn: func(context.Context, *sql.Tx, []string) (map[string]bool, error) {
		return map[string]bool{}, nil
	}}
	rows, gaps, err := questionrelations.ReadTasks(ctx, unreadable, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	testutil.FailErr(t, "read tasks beside an unreadable job", err)
	if want := (recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadableRecord, Subject: "job-1", Count: 1}); len(rows) != 0 || len(gaps) != 1 || gaps[0] != want {
		t.Fatalf("unreadable job = %+v with gaps %+v, want no row and %+v", rows, gaps, want)
	}
}

func TestElapsedAndCalendarTimeRelations(t *testing.T) {
	base := time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC)

	oneShot := questionrelations.ReadElapsed()
	if len(oneShot) != 1 || oneShot[0].Ms != 0 {
		t.Fatalf("one-shot elapsed = %+v, want [{Ms:0}]", oneShot)
	}
	// The repeated hour is due in its first pass, and the missing hour never shows.
	for now, want := range map[string][2]string{
		"2026-11-01T05:30:00Z": {"01:30", "2026-11-01T05:30:00Z"},
		"2026-11-01T06:30:00Z": {"01:30", "2026-11-01T05:30:00Z"},
		"2026-03-08T06:59:00Z": {"01:59", "2026-03-08T06:59:00Z"},
		"2026-03-08T07:00:00Z": {"03:00", "2026-03-08T07:00:00Z"},
	} {
		at, err := time.Parse(time.RFC3339, now)
		testutil.FailErr(t, "parse "+now, err)
		rows, err := questionrelations.ReadCalendar(questionrelations.ReaderContext{
			Now: func() time.Time { return at }, DefaultZone: "America/New_York",
		}, recordrelations.Request{})
		testutil.FailErr(t, "read the calendar at "+now, err)
		if len(rows) != 1 || rows[0].Time != want[0] || rows[0].At != want[1] || rows[0].Zone != "America/New_York" {
			t.Errorf("calendar at %s = %+v, want %v", now, rows, want)
		}
	}
	if _, err := questionrelations.ReadCalendar(questionrelations.ReaderContext{Now: func() time.Time { return base }},
		recordrelations.Request{Equal: map[string]any{"zone": "Nowhere/Land"}}); err == nil {
		t.Error("an unknown zone was read as another one")
	}
	// Local is the host's zone, and a host that does not name its own needs one named.
	local := recordrelations.Request{Equal: map[string]any{"zone": "Local"}}
	rows, err := questionrelations.ReadCalendar(questionrelations.ReaderContext{Now: func() time.Time { return base }, DefaultZone: "Asia/Kathmandu"}, local)
	testutil.FailErr(t, "read the calendar in the local zone", err)
	if len(rows) != 1 || rows[0].Zone != "Asia/Kathmandu" {
		t.Errorf("local calendar = %+v, want the host's zone", rows)
	}
	for _, req := range []recordrelations.Request{local, {}} {
		var missing *recordrelations.FilterRequiredError
		if _, err := questionrelations.ReadCalendar(questionrelations.ReaderContext{Now: func() time.Time { return base }}, req); !errors.As(err, &missing) || missing.Column != "zone" {
			t.Errorf("calendar on a host without a zone name = %v, want a request for the zone", err)
		}
	}
}

func TestCatalogExcludesInternalReaders(t *testing.T) {
	for _, internal := range []string{"event_log", "worker_decision_log", "worker_results", "worker_result_dispositions"} {
		if _, ok := recordrelations.Lookup(internal); ok {
			t.Fatalf("internal reader %q must not appear in agent-public recordrelations catalog", internal)
		}
	}
	for _, pub := range []string{"tasks", "events", "requirements", "worker_details", "scan_details", "decision_details", "elapsed", "calendar"} {
		if _, ok := recordrelations.Lookup(pub); !ok {
			t.Fatalf("expected public relation %q in recordrelations catalog", pub)
		}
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
	defer func() { _ = rtx.Rollback() }()
	coordReqs, _, err := questionrelations.ReadRequirements(ctx, questionrelations.ReaderContext{
		Tx:    rtx,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "decision"}})
	if err != nil || len(coordReqs) != 1 || coordReqs[0].Id != decID || coordReqs[0].State != "open" {
		t.Fatalf("coord decision reqs = (%+v, %v), want 1 open row %s", coordReqs, err, decID)
	}
	w2Reqs, _, err := questionrelations.ReadRequirements(ctx, questionrelations.ReaderContext{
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
	if err := questionledgers.ClearDecisionsOfJobTx(ctx, ctxTx, "job-1", time.Now().UTC()); err != nil {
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
	afterReqs, _, err := questionrelations.ReadRequirements(ctx, questionrelations.ReaderContext{
		Tx:    rtx2,
		Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
	}, recordrelations.Request{Equal: map[string]any{"kind": "decision"}})
	if err != nil || len(afterReqs) != 1 || afterReqs[0].State != "void" || afterReqs[0].Reason == nil || *afterReqs[0].Reason != "cleared" {
		t.Fatalf("cleared decision reqs = (%+v, %v), want void/cleared", afterReqs, err)
	}
}

// A reader with fewer permissions has its own numbering without gaps, and neither
// a filter on kind nor a later read changes it.
func TestRestrictedBasisStableAcrossKindFilterAndLaterReads(t *testing.T) {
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

	tx, err := store.BeginTx(ctx, nil)
	if err != nil {
		testutil.FailErr(t, "begin write tx", err)
	}
	// Withheld session event before task start.
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-pre", SourceRecordID: "scan-pre", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append withheld scan 1", err)
	}
	// Allowed coordination kind #1 before task start.
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "notice", TaskID: "job-1", SourceRecordID: "notice-pre",
	}); err != nil {
		testutil.FailErr(t, "append notice-pre", err)
	}
	// Task starts after 1 coordination event (and 1 withheld session event).
	if err := questionledgers.RecordTaskStartedTx(ctx, tx, "worker", "job-1"); err != nil {
		testutil.FailErr(t, "record start", err)
	}
	// Interleaved withheld session event.
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-mid", SourceRecordID: "scan-mid", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append withheld scan 2", err)
	}
	// Allowed coordination kind #2 (worker_finished) and kind #3 (result_published).
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "worker_finished", TaskID: "job-1", SourceRecordID: "job-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append worker_finished", err)
	}
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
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
	defer func() { _ = rtx.Rollback() }()
	rc := questionrelations.ReaderContext{Tx: rtx, Reach: restrictedReach, Guards: settledGuards()}

	// Unfiltered restricted read: seq = 1 (notice), 2 (worker_finished), 3 (result_published).
	allEvs, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{})
	if err != nil || len(allEvs) != 3 {
		t.Fatalf("restricted unfiltered = (%+v, %v), want 3 rows", allEvs, err)
	}
	if allEvs[0].Seq != 1 || allEvs[0].Kind != "notice" ||
		allEvs[1].Seq != 2 || allEvs[1].Kind != "worker_finished" ||
		allEvs[2].Seq != 3 || allEvs[2].Kind != "result_published" {
		t.Fatalf("restricted unfiltered seqs = %+v, want [1:notice 2:worker_finished 3:result_published]", allEvs)
	}
	visEpoch := allEvs[0].Epoch

	resEvs, _, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{
		Equal: map[string]any{"kind": "result_published"},
	})
	if err != nil || len(resEvs) != 1 || resEvs[0].Seq != 3 || resEvs[0].Epoch != visEpoch {
		t.Fatalf("filtered result_published = (%+v, %v), want single row seq=3 epoch=%s", resEvs, err, visEpoch)
	}

	tasks, _, err := questionrelations.ReadTasks(ctx, rc, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(tasks) != 1 || tasks[0].StartedSeq == nil || *tasks[0].StartedSeq != 1 || tasks[0].SettledSeq == nil || *tasks[0].SettledSeq != 3 {
		t.Fatalf("restricted tasks = (%+v, %v), want started_seq=1 settled_seq=3", tasks, err)
	}
	_ = rtx.Rollback()

	// A later read keeps every seq, the same visible_epoch and the bounds (1, 3).
	rtx2, err := store.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		testutil.FailErr(t, "begin second read tx", err)
	}
	defer func() { _ = rtx2.Rollback() }()
	rc2 := questionrelations.ReaderContext{Tx: rtx2, Reach: restrictedReach, Guards: settledGuards()}

	afterEvs, _, err := questionrelations.ReadEvents(ctx, rc2, recordrelations.Request{})
	if err != nil || len(afterEvs) == 0 {
		t.Fatalf("later restricted events = (%+v, %v)", afterEvs, err)
	}
	last := afterEvs[len(afterEvs)-1]
	if last.Kind != "result_published" || last.Seq != 3 || last.Epoch != visEpoch {
		t.Fatalf("later last event = %+v, want result_published seq=3 epoch=%s", last, visEpoch)
	}
	afterTasks, _, err := questionrelations.ReadTasks(ctx, rc2, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(afterTasks) != 1 || afterTasks[0].StartedSeq == nil || *afterTasks[0].StartedSeq != 1 || afterTasks[0].SettledSeq == nil || *afterTasks[0].SettledSeq != 3 {
		t.Fatalf("later restricted tasks = (%+v, %v), want unchanged started_seq=1 settled_seq=3", afterTasks, err)
	}
}

// A worker's session that is bound to a job late starts reading the job where its
// own sequence stood then, not at its beginning.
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
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-1", SourceRecordID: "scan-1", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append prior child event 1", err)
	}
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
		Kind: "scan_finished", TaskID: "scan-2", SourceRecordID: "scan-2", TaskOutcome: "succeeded",
	}); err != nil {
		testutil.FailErr(t, "append prior child event 2", err)
	}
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
	if err := questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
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
	parentTasks, _, err := questionrelations.ReadTasks(ctx, questionrelations.ReaderContext{
		Tx:     rtx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "coord-1"}},
		Guards: settledGuards(),
	}, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(parentTasks) != 1 || parentTasks[0].StartedSeq == nil || *parentTasks[0].StartedSeq != 0 || parentTasks[0].SettledSeq == nil || *parentTasks[0].SettledSeq != 1 {
		t.Fatalf("parent tasks = (%+v, %v), want started_seq=0 settled_seq=1", parentTasks, err)
	}

	// The child was bound after two of its own events.
	childTasks, _, err := questionrelations.ReadTasks(ctx, questionrelations.ReaderContext{
		Tx:     rtx,
		Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "worker-reused", IsWorker: true}},
		Guards: settledGuards(),
	}, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	if err != nil || len(childTasks) != 1 || childTasks[0].StartedSeq == nil || *childTasks[0].StartedSeq != 2 || childTasks[0].SettledSeq == nil || *childTasks[0].SettledSeq != 3 {
		t.Fatalf("late child tasks = (%+v, %v), want started_seq=2 settled_seq=3", childTasks, err)
	}
}

// Whatever withholds coordination between a session's work, its events keep
// their numbers and their epoch while work begins and ends, so a position stays
// valid. Only the rows of that work come and go, and a read names them as missing.
func TestWorkThatComesAndGoesKeepsTheNumberingOfEvents(t *testing.T) {
	ctx := t.Context()
	store := openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	seedSession(t, store, "coord-1", "")
	seedSession(t, store, "worker-1", "coord-1")
	_, err := store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, prompt, brief, status, created_at)
		VALUES ('job-1', ?, 'coord-1', 'worker-1', 'implementer', '', '', 'complete', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed job", err)
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	for _, scan := range []string{"scan-1", "scan-2"} {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
			VALUES (?, '/tmp/s', '["security"]', 'complete', ?, ?)`, scan, now, scan)
		testutil.FailErr(t, "seed scan", err)
		_, err = tx.ExecContext(ctx, `INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES ('coord-1', ?, ?)`, scan, now)
		testutil.FailErr(t, "bind scan", err)
		testutil.FailErr(t, "finish scan", questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind: "scan_finished", TaskID: scan, SourceRecordID: scan, TaskOutcome: "succeeded",
		}))
		testutil.FailErr(t, "notice", questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind: "notice", TaskID: "job-1", SourceRecordID: "notice after " + scan,
		}))
	}

	scans := map[recordrelations.Kind]bool{recordrelations.SessionKind: true}
	coordination := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	for name, closed := range map[string]recordrelations.Reach{
		"the profile": {Kinds: scans},
		"a deny rule": {Kinds: scans, DeniedKinds: coordination},
		"an ask rule": {Kinds: recordrelations.AllKinds(), AskKinds: coordination},
	} {
		closed.Topology.SessionID = "coord-1"
		open := closed
		open.DeniedKinds, open.Topology.CoordinationOpen = nil, true
		epochs := map[string]bool{}
		for _, state := range []struct {
			reach recordrelations.Reach
			want  []int64
			gaps  int
		}{{closed, []int64{1, 3}, 1}, {open, []int64{1, 2, 3, 4}, 0}, {closed, []int64{1, 3}, 1}} {
			rows, gaps, err := questionrelations.ReadEvents(ctx, questionrelations.ReaderContext{Tx: tx, Reach: state.reach}, recordrelations.Request{})
			testutil.FailErr(t, "read events", err)
			var got []int64
			for _, row := range rows {
				got = append(got, row.Seq)
				epochs[row.Epoch] = true
			}
			if !slices.Equal(got, state.want) || len(gaps) != state.gaps {
				t.Errorf("%s withholds, work open %t: events %v with gaps %v, want %v", name, state.reach.Topology.CoordinationOpen, got, gaps, state.want)
			}
		}
		if len(epochs) != 1 {
			t.Errorf("%s withholds: the events have %d epochs", name, len(epochs))
		}
	}
}

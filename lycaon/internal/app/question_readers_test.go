package app

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func questionReaders(store *db.Store, reach recordrelations.Reach) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	unchanged := func(tools.ToolContext) progress.ContentNow {
		return func(_ context.Context, declared progress.VerificationArtifact) (progress.VerificationArtifact, bool, error) {
			return declared, true, nil
		}
	}
	newQuestionReadersBinder(store, unchanged)(tools.ToolContext{}, &reach, readers)
	(&scanrecords.Provider{Passes: scan.NewSQLStore(store).FullPasses}).BindSession(readers, func(ctx context.Context) (scanrecords.SessionSummaryScope, error) {
		scope := scanrecords.SessionSummaryScope{ProjectID: testdbseed.DefaultProjectID, SessionID: reach.Topology.SessionID, Authorized: true}
		rows, err := store.QueryContext(ctx, "SELECT DISTINCT canonical_path FROM code_scans")
		if err != nil {
			return scope, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var folder scanfindings.InventoryScope
			if err := rows.Scan(&folder.RootPath); err != nil {
				return scope, err
			}
			scope.Folders = append(scope.Folders, folder)
		}
		return scope, rows.Err()
	})
	return readers
}

func setPendingFeedback(t *testing.T, store *db.Store, sessionID string, pending bool) {
	t.Helper()
	_, err := store.ExecContext(t.Context(), `
		UPDATE workflow_runs SET vars_json = json_object('user_feedback', json_object('phase-1', json_object('pending', json(?))))
		WHERE session_id = ?`, strconv.FormatBool(pending), sessionID)
	testutil.FailErr(t, "set pending feedback", err)
}

func openHostRecordsTestDB(t *testing.T) *db.Store {
	t.Helper()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "coord-1", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, store, "child-1", "coord-1")
	return store
}

func TestHostRecordReadersAssemblyAndGuardFacts(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	testdbseed.InsertSessionWorkflowRun(t, store, "run-1", "coord-1", "running")

	reach := recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true, recordrelations.SessionKind: true},
	}
	readers := questionReaders(store, reach)

	statement, scope := db.WithReadScope(ctx)
	defer scope.Close()
	reqs, _, err := readers.Requirements(statement, recordrelations.Request{})
	testutil.FailErr(t, "read initial requirements", err)
	got := map[string]string{}
	for _, r := range reqs {
		got[r.Kind] = r.State
	}
	if got["workers_idle"] != "met" || got["scans_settled"] != "met" || got["user_input"] != "met" {
		t.Fatalf("initial requirements = %v, want all met", got)
	}

	setPendingFeedback(t, store, "coord-1", true)
	userInput := recordrelations.Request{Equal: map[string]any{"kind": "user_input"}}
	reqs, _, err = readers.Requirements(statement, userInput)
	testutil.FailErr(t, "reread user input in the original statement", err)
	if len(reqs) != 1 || reqs[0].State != "met" {
		t.Fatalf("statement saw feedback committed after it began: %+v", reqs)
	}
	scope.Close()
	reqs, _, err = readers.Requirements(ctx, userInput)
	testutil.FailErr(t, "read user_input open", err)
	if len(reqs) != 1 || reqs[0].State != "open" {
		t.Fatalf("user_input with pending feedback = %+v, want open", reqs)
	}

	// A finished worker is not idle until its outcome was delivered.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = store.ExecContext(ctx, `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, workspace_key, created_at)
		VALUES ('job-idle-1', ?, 'coord-1', 'child-1', 'implementer', 'complete', 'work', 'work', 'ws-1', ?)`, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed completed unacknowledged job", err)
	_, err = store.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at)
		VALUES ('result-idle-1', 'job-idle-1', 'complete', '{"status":"complete"}', ?)`, now)
	testutil.FailErr(t, "seed undelivered result", err)
	reqs, _, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}})
	testutil.FailErr(t, "read workers_idle before delivery ack", err)
	if len(reqs) != 1 || reqs[0].State != "open" {
		t.Fatalf("workers_idle before outcome delivery = %+v, want open", reqs)
	}

	_, err = store.ExecContext(ctx, `
		UPDATE worker_results SET delivered_at = ? WHERE worker_job_id = 'job-idle-1'`, now)
	testutil.FailErr(t, "ack worker outcome delivery", err)
	reqs, _, err = readers.Requirements(ctx, recordrelations.Request{Equal: map[string]any{"kind": "workers_idle"}})
	testutil.FailErr(t, "read workers_idle after delivery ack", err)
	if len(reqs) != 1 || reqs[0].State != "met" {
		t.Fatalf("workers_idle after outcome delivery = %+v, want met", reqs)
	}
}

// A finished worker's row says whether that worker works on by itself; a worker
// that has not finished has no answer yet.
func TestWorkerTaskRowsSayWhetherTheWorkerCarriesOn(t *testing.T) {
	ctx := t.Context()
	store := openHostRecordsTestDB(t)
	rounds := []struct {
		job, status, result string
		settled, next       any
		want                *int64
	}{
		{job: "job-continues", status: "complete", result: `{"status":"partial"}`, settled: "2026-05-01T10:05:00Z", next: 2, want: new(int64(1))},
		{job: "job-finished", status: "complete", result: `{"status":"complete"}`, settled: "2026-05-01T10:15:00Z", want: new(int64(0))},
		{job: "job-running", status: "running"},
	}
	_, err := store.ExecContext(ctx, `
		INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
		VALUES ('worker', ?, 'coord-1', 'worker', 'implementer', 'write', 'op', '2026-05-01T10:00:00Z', '2026-05-01T10:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert worker", err)
	for i, round := range rounds {
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, result_json, prompt, brief, created_at)
			VALUES (?, ?, 'coord-1', 'implementer', ?, ?, 'work', 'work', '2026-05-01T10:00:00Z')`, round.job, testdbseed.DefaultProjectID, round.status, round.result)
		testutil.FailErr(t, "insert "+round.job, err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, next_round, legacy_folder_holders)
			VALUES ('worker', ?, ?, 'local', ?, '2026-05-01T10:00:00Z', ?4, ?5, CASE WHEN ?4 IS NOT NULL THEN 0 END)`, i+1, round.job, round.job, round.settled, round.next)
		testutil.FailErr(t, "insert round of "+round.job, err)
	}

	readers := questionReaders(store, recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: "coord-1"},
		Kinds:    map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
	})
	tasks, _, err := readers.Tasks(ctx, recordrelations.Request{Equal: map[string]any{"kind": "worker"}})
	testutil.FailErr(t, "read tasks", err)
	got := make(map[string]*int64, len(tasks))
	for _, task := range tasks {
		got[task.Id] = task.CarriesOn
	}
	for _, round := range rounds {
		carriesOn, listed := got[round.job]
		if !listed || (carriesOn == nil) != (round.want == nil) || (carriesOn != nil && *carriesOn != *round.want) {
			t.Errorf("%s: listed %t, carries_on %v, want %v", round.job, listed, carriesOn, round.want)
		}
	}
}

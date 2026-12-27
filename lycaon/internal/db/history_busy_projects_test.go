package db

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Retention keeps every project whose sessions, workers or workflow runs hold
// a state their vocabulary declares busy, and only those.
func TestHistoryBusyProjectsFollowDeclaredGroups(t *testing.T) {
	database := openTestDB(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	project := func(t *testing.T) (projectID, sessionID string) {
		t.Helper()
		projectID, sessionID = uuid.NewString(), uuid.NewString()
		testdbseed.InsertSession(t, database, sessionID, projectID)
		return projectID, sessionID
	}
	assertBusy := func(t *testing.T, projectID string, want bool) {
		t.Helper()
		var busy bool
		err := database.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM history_busy_projects WHERE project_id = ?)`, projectID).Scan(&busy)
		testutil.FailErr(t, "read history_busy_projects", err)
		if busy != want {
			t.Fatalf("busy = %v, want %v", busy, want)
		}
	}
	insertWorker := func(t *testing.T, projectID string, status api.WorkerStatus, merge *api.WorkerMergeStatus) {
		t.Helper()
		child := uuid.NewString()
		testdbseed.InsertSession(t, database, child, projectID)
		_, err := database.ExecContext(t.Context(), `
			INSERT INTO worker_jobs (id, project_id, child_session_id, agent_type, prompt, brief, created_at, status, hold_reason, merge_status)
			VALUES (?1, ?2, ?3, 'implementer', '', '', ?4, ?5, CASE ?5 WHEN 'held' THEN 'round' ELSE '' END, ?6)`,
			uuid.NewString(), projectID, child, now, string(status), merge)
		testutil.FailErr(t, "insert worker job", err)
	}

	for _, status := range api.AllSessionStatusValues() {
		t.Run("session "+string(status), func(t *testing.T) {
			projectID, sessionID := project(t)
			_, err := database.ExecContext(t.Context(), `UPDATE sessions SET status = ? WHERE id = ?`, string(status), sessionID)
			testutil.FailErr(t, "set session status", err)
			assertBusy(t, projectID, status.IsWorking())
		})
	}
	for _, status := range api.AllWorkerStatusValues() {
		t.Run("worker "+string(status), func(t *testing.T) {
			projectID, _ := project(t)
			insertWorker(t, projectID, status, nil)
			assertBusy(t, projectID, !status.IsTerminal())
		})
	}
	for _, merge := range api.AllWorkerMergeStatusValues() {
		t.Run("merge "+string(merge), func(t *testing.T) {
			projectID, _ := project(t)
			insertWorker(t, projectID, api.WorkerStatusComplete, &merge)
			assertBusy(t, projectID, merge.IsInFlight())
		})
	}
	operations := AllWorkflowVerdictOperationStatusValues()
	if len(operations) == 0 {
		t.Fatal("no workflow verdict states to check for retention")
	}
	for _, status := range api.AllWorkflowRunStatusValues() {
		t.Run("workflow run "+string(status), func(t *testing.T) {
			projectID, sessionID := project(t)
			runID := uuid.NewString()
			var completedAt, failure *string
			if status.IsTerminal() {
				completedAt = &now
			}
			if status == api.WorkflowRunStatusFailed {
				reason := `{"code":"test_failure","message":"test failure","retryable":false}`
				failure = &reason
			}
			_, err := database.ExecContext(t.Context(), `
				INSERT INTO workflow_runs (id, session_id, project_id, workflow_id, workflow_version, status, revision, current_phase, created_at, updated_at, completed_at, failure_json)
				VALUES (?, ?, ?, 'test-workflow', '1.0.0', ?, 1, 'test-phase', ?, ?, ?, ?)`,
				runID, sessionID, projectID, string(status), now, now, completedAt, failure)
			testutil.FailErr(t, "insert workflow run", err)
			assertBusy(t, projectID, status.IsActive())

			// Failed runs are terminal, but their receipts are still evidence.
			old := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
			for _, operation := range operations {
				id := runID + "/" + string(operation)
				_, err := database.ExecContext(t.Context(), `INSERT INTO workflow_verdict_operations
					(tool_call_id, run_id, source_revision, phase, input_digest, evidence_record_id, evidence_json, status, created_at, updated_at)
					VALUES (?, ?, 1, 'test-phase', 'digest', ?, '{}', ?, ?, ?)`, id, runID, id, operation, old, old)
				testutil.FailErr(t, "insert workflow verdict", err)
			}
			_, err = database.ExecContext(t.Context(), retainWorkflowVerdictOperationsSQL, now, len(operations))
			testutil.FailErr(t, "purge workflow verdicts", err)
			for _, operation := range operations {
				id := runID + "/" + string(operation)
				retained := rowExists(t, database, "SELECT 1 FROM workflow_verdict_operations WHERE tool_call_id = ?", id)
				want := operation.IsInFlight() || !status.IsTerminal() || status == api.WorkflowRunStatusFailed
				if retained != want {
					t.Errorf("run %q verdict %q retained = %v, want %v", status, operation, retained, want)
				}
			}
		})
	}
}

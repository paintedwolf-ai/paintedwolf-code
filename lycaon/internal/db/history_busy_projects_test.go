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
			VALUES (?1, ?2, ?3, 'implementer', '', '', ?4, ?5, CASE ?5 WHEN 'held' THEN 'pause' ELSE '' END, ?6)`,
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

func TestHistoryBusyProjectsIsolatesEveryRetentionContributor(t *testing.T) {
	database := openTestDB(t)
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339Nano)

	idleProject, idleSession := uuid.NewString(), uuid.NewString()
	testdbseed.InsertSession(t, database, idleSession, idleProject)

	newProject := func(t *testing.T) (projectID, sessionID string) {
		t.Helper()
		projectID, sessionID = uuid.NewString(), uuid.NewString()
		testdbseed.InsertSession(t, database, sessionID, projectID)
		return projectID, sessionID
	}
	assertBusy := func(t *testing.T, projectID string, want bool) {
		t.Helper()
		var busy, idleBusy bool
		testutil.FailErr(t, "read target busy", database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_busy_projects WHERE project_id = ?)`, projectID).Scan(&busy))
		testutil.FailErr(t, "read idle busy", database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM history_busy_projects WHERE project_id = ?)`, idleProject).Scan(&idleBusy))
		if busy != want {
			t.Fatalf("project busy = %v, want %v", busy, want)
		}
		if idleBusy {
			t.Fatal("unrelated idle project unexpectedly marked busy")
		}
	}
	seedDoc := func(t *testing.T, projectID string, dirty, diverged int, held string) (rootID, fileID, docID string) {
		t.Helper()
		rootID, fileID, docID = uuid.NewString(), uuid.NewString(), uuid.NewString()
		_, err := database.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, kind, added_at) VALUES (?, ?, ?, 'primary', ?)`,
			rootID, projectID, "/proj/"+projectID, now)
		testutil.FailErr(t, "seed root", err)
		_, err = database.ExecContext(ctx, `INSERT INTO source_files (id, project_id, root_id, path, created_at, updated_at) VALUES (?, ?, ?, 'a.txt', ?, ?)`,
			fileID, projectID, rootID, now, now)
		testutil.FailErr(t, "seed file", err)
		_, err = database.ExecContext(ctx, `INSERT INTO editor_documents
			(branch_id, id, project_id, file_id, root_id, path, draft, base_content, base_sha256, encoding, size_bytes, eol, base_eol, dirty, diverged, created_at, updated_at, opened_at, held_agent_version_id)
			VALUES ('', ?, ?, ?, ?, 'a.txt', '', '', '', 'utf-8', 0, 'lf', 'lf', ?, ?, ?, ?, ?, ?)`,
			docID, projectID, fileID, rootID, dirty, diverged, now, now, now, held)
		testutil.FailErr(t, "seed editor document", err)
		return rootID, fileID, docID
	}

	for _, tc := range []struct {
		name            string
		dirty, diverged int
		held            string
		want            bool
	}{
		{"clean", 0, 0, "", false},
		{"dirty", 1, 0, "", true},
		{"diverged", 0, 1, "", true},
		{"held_agent_version", 0, 0, "ver-1", true},
	} {
		t.Run("editor_document/"+tc.name, func(t *testing.T) {
			projectID, _ := newProject(t)
			seedDoc(t, projectID, tc.dirty, tc.diverged, tc.held)
			assertBusy(t, projectID, tc.want)
		})
	}

	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"queued", true},
		{"running", true},
		{"complete", false},
	} {
		t.Run("prompt_submission/"+tc.status, func(t *testing.T) {
			projectID, sessionID := newProject(t)
			_, err := database.ExecContext(ctx, `INSERT INTO prompt_submissions
				(id, session_id, admission_seq, project_id, input_digest, input_json, status, origin, created_at)
				VALUES (?, ?, 1, ?, 'd', '{}', ?, 'user', ?)`,
				uuid.NewString(), sessionID, projectID, tc.status, now)
			testutil.FailErr(t, "seed prompt submission", err)
			assertBusy(t, projectID, tc.want)
		})
	}

	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"prepared", true},
		{"file_applied", true},
		{"diverged", true},
		{"committed", false},
	} {
		t.Run("source_mutation/"+tc.status, func(t *testing.T) {
			projectID, _ := newProject(t)
			_, err := database.ExecContext(ctx, `INSERT INTO source_mutations
				(id, project_id, kind, input_digest, plan_json, status, created_at, updated_at)
				VALUES (?, ?, 'write', 'd', '{}', ?, ?, ?)`,
				uuid.NewString(), projectID, tc.status, now, now)
			testutil.FailErr(t, "seed source mutation", err)
			assertBusy(t, projectID, tc.want)
		})
	}

	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"prepared", true},
		{"file_applied", true},
		{"conflict", true},
		{"complete", false},
	} {
		t.Run("editor_mutation/"+tc.status, func(t *testing.T) {
			projectID, _ := newProject(t)
			rootID, fileID, docID := seedDoc(t, projectID, 0, 0, "")
			_, err := database.ExecContext(ctx, `INSERT INTO editor_mutations
				(branch_id, id, input_digest, document_id, project_id, file_id, root_id, path, expected_sha256, after_sha256, encoding, content, draft_revision, eol, status, created_at, updated_at, origin)
				VALUES ('', ?, 'd', ?, ?, ?, ?, 'a.txt', '', '', 'utf-8', '', 1, 'lf', ?, ?, ?, 'agent')`,
				uuid.NewString(), docID, projectID, fileID, rootID, tc.status, now, now)
			testutil.FailErr(t, "seed editor mutation", err)
			assertBusy(t, projectID, tc.want)
		})
	}

	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"pending", true},
		{"resolved", false},
	} {
		t.Run("checkpoint_scope/"+tc.status, func(t *testing.T) {
			projectID, sessionID := newProject(t)
			_, err := database.ExecContext(ctx, `INSERT INTO checkpoints
				(id, session_id, project_id, kind, status, created_at)
				VALUES (?, ?, ?, 'tool_approval', ?, ?)`,
				uuid.NewString(), sessionID, projectID, tc.status, now)
			testutil.FailErr(t, "seed checkpoint", err)
			assertBusy(t, projectID, tc.want)
		})
	}

	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"prepared", true},
		{"applying", true},
		{"files_applied", true},
		{"diverged", true},
		{"committed", false},
	} {
		t.Run("rewind_operation/"+tc.status, func(t *testing.T) {
			projectID, sessionID := newProject(t)
			_, err := database.ExecContext(ctx, `INSERT INTO rewind_operations
				(id, session_id, anchor_message_id, input_digest, project_dir, journal_path, status, error, created_at, updated_at)
				VALUES (?, ?, 'anchor', 'd', '/proj', '/journal.json', ?, '', ?, ?)`,
				uuid.NewString(), sessionID, tc.status, now, now)
			testutil.FailErr(t, "seed rewind operation", err)
			assertBusy(t, projectID, tc.want)
		})
	}
}

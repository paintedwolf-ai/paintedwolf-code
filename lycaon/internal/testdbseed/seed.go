package testdbseed

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const DefaultProjectID = "00000000-0000-4000-8000-000000000001"

type store interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// InsertProject seeds a project and its outside namespace.
func InsertProject(t testing.TB, sqlDB store, projectID string) {
	t.Helper()
	now := formatTime(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO projects (id, name, last_opened_at, created_at, roots_generation)
		VALUES (?, NULL, ?, ?, 0)
	`, projectID, now, now)
	testutil.FailErr(t, "insert project", err)
	_, err = sqlDB.ExecContext(t.Context(), `
		INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind)
		SELECT ?, id, '', 'outside', 0, created_at, 'outside' FROM projects WHERE id = ?
		ON CONFLICT(project_id, path) DO NOTHING
	`, uuid.NewString(), projectID)
	testutil.FailErr(t, "insert outside namespace", err)
}

// InsertProjectRoot attaches one folder root.
func InsertProjectRoot(t *testing.T, sqlDB store, projectID, path string) string {
	t.Helper()
	return InsertProjectRootWithID(t, sqlDB, projectID, uuid.NewString(), path)
}

// InsertProjectRootWithID attaches a folder root with a caller-selected identity.
func InsertProjectRootWithID(t *testing.T, sqlDB store, projectID, rootID, path string) string {
	t.Helper()
	InsertProject(t, sqlDB, projectID)
	var existing int
	err := sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM project_roots WHERE project_id = ? AND kind != 'outside'`, projectID).Scan(&existing)
	testutil.FailErr(t, "count project roots", err)
	isPrimary := 0
	if existing == 0 {
		isPrimary = 1
	}
	now := formatTime(time.Now().UTC())
	_, err = sqlDB.ExecContext(t.Context(), `
		INSERT INTO project_roots (id, project_id, path, label, variable, is_primary, added_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, rootID, projectID, path, rootID, rootVariable(rootID), isPrimary, now)
	testutil.FailErr(t, "insert project root", err)
	return rootID
}

// rootVariable names a folder for programs. Every attached folder has such a
// name, and a chat reaches none without it.
func rootVariable(rootID string) string {
	return "root_" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, strings.ToLower(rootID))
}

// InsertScan records a scan in one state.
func InsertScan(t testing.TB, sqlDB store, scanID string, status api.CodeScanStatus) {
	t.Helper()
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key)
		VALUES (?, '/scanned', '[]', ?, ?, ?)
	`, scanID, status, formatTime(time.Now().UTC()), scanID)
	testutil.FailErr(t, "insert scan", err)
}

// InsertDraftScratchRoot attaches the primary draft root.
func InsertDraftScratchRoot(t *testing.T, sqlDB store, projectID string) (rootID, scratchPath string) {
	t.Helper()
	scratch, err := draftScratchPath(projectID)
	testutil.FailErr(t, "draft workspace", err)
	err = os.MkdirAll(scratch, 0o700)
	testutil.FailErr(t, "create draft workspace", err)
	return InsertProjectRoot(t, sqlDB, projectID, scratch), scratch
}

func draftScratchPath(projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return enginepaths.DraftWorkspaceUnder(dir, projectID), nil
}

// BindSessionWorkspace attaches a root and binds the session to it.
func BindSessionWorkspace(t *testing.T, database store, sessionID, path string) {
	t.Helper()
	var projectID string
	err := database.QueryRowContext(t.Context(), `SELECT project_id FROM sessions WHERE id = ?`, sessionID).Scan(&projectID)
	testutil.FailErr(t, "read session project", err)
	var rootID string
	err = database.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND path = ?`, projectID, path).Scan(&rootID)
	if errors.Is(err, sql.ErrNoRows) {
		rootID = InsertProjectRoot(t, database, projectID, path)
	} else {
		testutil.FailErr(t, "find workspace root", err)
	}
	_, err = database.ExecContext(t.Context(), `UPDATE sessions SET workspace_root_id = ? WHERE id = ?`, rootID, sessionID)
	testutil.FailErr(t, "bind session workspace", err)
}

// OrchestrationWorkspace binds a temporary session root.
func OrchestrationWorkspace(t *testing.T, database store, sessionID string) string {
	t.Helper()
	dir := t.TempDir()
	BindSessionWorkspace(t, database, sessionID, dir)
	return dir
}

func InsertSession(t testing.TB, sqlDB store, sessionID, projectID string) {
	t.Helper()
	InsertProject(t, sqlDB, projectID)
	now := formatTime(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO sessions (
			id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?1, 'agent')
	`, sessionID, projectID, now, now, now)
	testutil.FailErr(t, "insert session", err)
}

// InsertChildSession creates a worker session with its parent's durable lineage.
func InsertChildSession(t testing.TB, sqlDB store, sessionID, parentID string) {
	t.Helper()
	now := formatTime(time.Now().UTC())
	result, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (
		id, project_id, owner_person_id, workspace_root_id, posture, status,
		parent_session_id, root_session_id, created_at, activity_at, updated_at
	) SELECT ?, project_id, owner_person_id, workspace_root_id, 'build', 'idle',
		id, root_session_id, ?, ?, ? FROM sessions WHERE id = ?`,
		sessionID, now, now, now, parentID)
	testutil.FailErr(t, "insert child session", err)
	rows, err := result.RowsAffected()
	testutil.FailErr(t, "count inserted child sessions", err)
	if rows != 1 {
		t.Fatalf("parent session %q missing", parentID)
	}
}

// InsertWorkflowRun inserts a minimal running workflow for FK-backed tests.
func InsertWorkflowRun(t testing.TB, sqlDB store, runID, sessionID, projectID string) {
	t.Helper()
	InsertSession(t, sqlDB, sessionID, projectID)
	now := formatTime(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO workflow_runs (
			id, session_id, project_id, workflow_id, workflow_version,
			status, revision, current_phase, created_at, updated_at
		) VALUES (?, ?, ?, 'test-workflow', '1.0.0', 'running', 1, 'test-phase', ?, ?)
	`, runID, sessionID, projectID, now, now)
	testutil.FailErr(t, "insert workflow run", err)
}

// InsertSessionWithRoot inserts a session bound to a primary project root path.
func InsertSessionWithRoot(t *testing.T, sqlDB store, sessionID, projectID, dir string) {
	t.Helper()
	rootID := InsertProjectRoot(t, sqlDB, projectID, dir)
	now := formatTime(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO sessions (
			id, project_id, owner_person_id, workspace_root_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), ?, 'build', 'idle', ?, ?, ?, ?1, 'agent')
	`, sessionID, projectID, rootID, now, now, now)
	testutil.FailErr(t, "insert session", err)
}

// InsertSessionEntry reserves one immutable transcript slot.
func InsertSessionEntry(t *testing.T, sqlDB store, entryID, sessionID string, ord int64) {
	t.Helper()
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES (?, ?, ?, ?)
	`, entryID, sessionID, ord, formatTime(time.Now().UTC()))
	testutil.FailErr(t, "insert session entry", err)
}

// OwnerID returns the host owner every store seeds at creation.
func OwnerID(t testing.TB, sqlDB store) string {
	t.Helper()
	var id string
	if err := sqlDB.QueryRowContext(context.Background(), `SELECT id FROM people WHERE role = 'owner'`).Scan(&id); err != nil {
		t.Fatalf("read host owner: %v", err)
	}
	return id
}

// OwnerCaller binds the store's host owner as the authenticated caller, as the
// API does for its device credential.
func OwnerCaller(t testing.TB, ctx context.Context, sqlDB store) context.Context {
	t.Helper()
	return people.WithCaller(ctx, people.Person{ID: OwnerID(t, sqlDB), Role: api.PersonRoleOwner})
}

// SetWorkerMergeStatus stores the merge state a settled worker job starts with.
func SetWorkerMergeStatus(t testing.TB, database store, jobID string, status api.WorkerMergeStatus) {
	t.Helper()
	result, err := database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = NULLIF(?, '') WHERE id = ?`, string(status), jobID)
	testutil.FailErr(t, "set worker merge status", err)
	changed, err := result.RowsAffected()
	testutil.FailErr(t, "count changed worker jobs", err)
	if changed != 1 {
		t.Fatalf("set merge status of worker job %s: %d rows changed", jobID, changed)
	}
}

// InsertWorkerJob inserts a minimal worker job and, when missing, its child
// session, for stores keyed by job and child.
func InsertWorkerJob(t testing.TB, sqlDB store, jobID, childSessionID string) {
	t.Helper()
	InsertProject(t, sqlDB, DefaultProjectID)
	now := formatTime(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO sessions (
			id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode
		) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?1, 'agent')
	`, childSessionID, DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)
	_, err = sqlDB.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (id, project_id, child_session_id, agent_type, prompt, brief, created_at)
		VALUES (?, ?, ?, 'implementer', '', '', ?)
	`, jobID, DefaultProjectID, childSessionID, now)
	testutil.FailErr(t, "insert worker job", err)
}

// InsertWorkerRound starts the round of a dispatched worker job: the next round
// of the worker its child session belongs to, or a new worker's first.
func InsertWorkerRound(t testing.TB, sqlDB store, jobID string) {
	t.Helper()
	now, newWorker := formatTime(time.Now().UTC()), "worker-"+jobID
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO workers
		(id, project_id, session_id, child_session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
		SELECT ?1, project_id, parent_session_id, child_session_id, substr(?1, 1, 64), 'implementer', 'write', ?1, ?2, ?2
		FROM worker_jobs j WHERE id = ?3
			AND NOT EXISTS (SELECT 1 FROM workers w WHERE w.child_session_id = j.child_session_id)`,
		newWorker, now, jobID)
	testutil.FailErr(t, "insert worker", err)
	var workerID string
	testutil.FailErr(t, "find the job's worker", sqlDB.QueryRowContext(t.Context(), `SELECT w.id
		FROM worker_jobs j JOIN workers w ON w.id = ? OR w.child_session_id = j.child_session_id
		WHERE j.id = ?`, newWorker, jobID).Scan(&workerID))
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_rounds
		(worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief)
		SELECT id, next_round_ordinal, ?, 'local', ?, ?, 'work' FROM workers WHERE id = ?`,
		jobID, "round-"+jobID, now, workerID)
	testutil.FailErr(t, "insert worker round", err)
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE workers SET next_round_ordinal = next_round_ordinal + 1 WHERE id = ?`, workerID)
	testutil.FailErr(t, "advance the worker's rounds", err)
}

// InsertPromptReceipt seeds the claimed receipt that a turn of the given origin
// begins from, and returns its ID.
func InsertPromptReceipt(t testing.TB, sqlDB store, sessionID, origin string) string {
	t.Helper()
	id, now := uuid.NewString(), formatTime(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO prompt_submissions (
			id, session_id, admission_seq, project_id, input_digest, input_json, status, claim_token, created_at, started_at, origin, submitted_by
		)
		SELECT ?1, id, (SELECT COALESCE(MAX(admission_seq), 0) + 1 FROM prompt_submissions WHERE session_id = ?2),
			project_id, 'digest', '{}', 'running', ?1, ?3, ?3, ?4, CASE WHEN ?4 = 'user' THEN owner_person_id END
		FROM sessions WHERE id = ?2
	`, id, sessionID, now, origin)
	testutil.FailErr(t, "insert prompt receipt", err)
	return id
}

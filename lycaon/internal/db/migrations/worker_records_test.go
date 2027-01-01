package migrations

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// storeWithDelegations is a store from before worker records: planned work with
// its parts, and jobs that wait for, build on or lack another job's result.
const storeWithDelegations = `
	PRAGMA foreign_keys = ON;
	CREATE TABLE projects (id TEXT PRIMARY KEY);
	CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_session_id TEXT);
	CREATE TABLE workflow_runs (id TEXT PRIMARY KEY);
	CREATE TABLE worker_jobs (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		parent_session_id TEXT NOT NULL,
		child_session_id TEXT,
		agent_type TEXT NOT NULL,
		scope_json TEXT,
		brief TEXT NOT NULL,
		status TEXT NOT NULL,
		execution_target TEXT NOT NULL,
		workflow_run_id TEXT,
		workflow_phase TEXT NOT NULL DEFAULT '',
		workflow_work_id TEXT NOT NULL DEFAULT '',
		delegation_id TEXT,
		leg_id TEXT,
		merge_status TEXT NOT NULL DEFAULT '',
		workspace_relpath TEXT,
		error TEXT,
		claim_token TEXT,
		heartbeat_at TEXT,
		lease_expires_at TEXT,
		created_at TEXT NOT NULL,
		completed_at TEXT
	);
	CREATE TABLE worker_results (
		id TEXT PRIMARY KEY,
		worker_job_id TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'complete',
		result_json TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	);
	CREATE TABLE worker_decisions (
		child_session_id TEXT PRIMARY KEY,
		job_id TEXT NOT NULL,
		decision_json TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	);
	CREATE TABLE worker_outcome_deliveries (
		worker_job_id TEXT PRIMARY KEY,
		delivered_at TEXT NOT NULL
	);
	CREATE TABLE landed_changes (
		id TEXT PRIMARY KEY,
		worker_job_id TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE TABLE worker_prerequisites (
		worker_job_id TEXT NOT NULL,
		prerequisite_id TEXT NOT NULL
	);
	CREATE TABLE delegations (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		coordinator_session_id TEXT NOT NULL,
		task TEXT NOT NULL,
		status TEXT NOT NULL,
		phase TEXT,
		workflow_run_id TEXT,
		blueprint_path TEXT,
		base_head_sha TEXT,
		created_at TEXT NOT NULL
	);
	CREATE TABLE delegation_legs (
		id TEXT NOT NULL,
		delegation_id TEXT NOT NULL,
		title TEXT NOT NULL,
		status TEXT NOT NULL,
		depends_on_json TEXT,
		files_json TEXT,
		completion_criteria_json TEXT,
		prompt TEXT,
		agent_type TEXT,
		worker_id TEXT,
		created_at TEXT NOT NULL,
		started_at TEXT,
		completed_at TEXT,
		PRIMARY KEY (delegation_id, id)
	);

	INSERT INTO projects VALUES ('proj-1');
	INSERT INTO sessions VALUES ('sess-1', 'proj-1', NULL), ('child-1', 'proj-1', 'sess-1');
	INSERT INTO workflow_runs VALUES ('run-1');

	INSERT INTO delegations VALUES
		('del-empty-new', 'proj-1', 'sess-1', 'empty task', 'canceled', 'plan', 'run-1', '.lycaon/plans/empty.md', 'sha-0', '2026-01-01T00:00:00Z'),
		('del-empty-bound', 'proj-1', 'sess-1', 'bound task', 'active', '', NULL, '.lycaon/plans/bound.md', 'sha-1', '2026-01-01T00:01:00Z'),
		('del-legs', 'proj-1', 'sess-1', 'planned work', 'active', 'work', 'run-1', '.lycaon/plans/work.md', 'sha-2', '2026-01-01T00:02:00Z');

	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, created_at, completed_at, workspace_relpath) VALUES (
		'job-bound', 'proj-1', 'sess-1', 'child-1', 'implementer', '{"mode":"write"}',
		'existing brief', 'complete', 'local', NULL, '', '', 'del-empty-bound', NULL,
		'merged', '2026-01-01T00:01:10Z', '2026-01-01T00:01:20Z', 'job-bound'
	);
	INSERT INTO worker_results (id, worker_job_id, created_at) VALUES ('res-bound', 'job-bound', '2026-01-01T00:01:20Z');
	INSERT INTO landed_changes VALUES ('land-bound', 'job-bound', '2026-01-01T00:01:25Z');
	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, created_at, completed_at) VALUES (
		'job-stacked-wait', 'proj-1', 'sess-1', 'child-2', 'implementer', '{"mode":"write","base_overlay_id":"job-bound"}',
		'stacked waiting job', 'pending', 'local', NULL, '', '', NULL, NULL,
		'', '2026-01-01T00:01:30Z', NULL
	);
	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, created_at, completed_at) VALUES (
		'job-unfinished-base', 'proj-1', 'sess-1', 'child-3', 'implementer', '{"mode":"write"}',
		'unfinished base', 'running', 'local', NULL, '', '', NULL, NULL,
		'', '2026-01-01T00:01:31Z', NULL
	);
	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, created_at, completed_at) VALUES (
		'job-stacked-missing', 'proj-1', 'sess-1', 'child-4', 'implementer', '{"mode":"write","base_overlay_id":"job-unfinished-base"}',
		'stacked on unfinished base', 'pending', 'local', NULL, '', '', NULL, NULL,
		'', '2026-01-01T00:01:32Z', NULL
	);
	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, created_at, completed_at) VALUES (
		'job-bad-scope', 'proj-1', 'sess-1', 'child-5', 'implementer', '{not-valid-json',
		'corrupt scope', 'pending', 'local', NULL, '', '', NULL, NULL,
		'', '2026-01-01T00:01:33Z', NULL
	);

	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, workspace_relpath, created_at, completed_at) VALUES (
		'job-stacked-complete', 'proj-1', 'sess-1', 'child-6', 'implementer', '{"mode":"write","base_overlay_id":"job-bound"}',
		'stacked completed pending overlay', 'complete', 'local', NULL, '', '', NULL, NULL,
		'pending', 'worker-branches/job-stacked-complete', '2026-01-01T00:01:34Z', '2026-01-01T00:01:35Z'
	);
	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, created_at, completed_at) VALUES (
		'job-stacked-read-wait', 'proj-1', 'sess-1', 'child-7', 'reviewer', '{"mode":"read","base_overlay_id":"job-bound"}',
		'stacked waiting read job', 'waiting', 'local', NULL, '', '', NULL, NULL,
		'', '2026-01-01T00:01:36Z', NULL
	);
	INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, scope_json, brief, status, execution_target, workflow_run_id, workflow_phase, workflow_work_id, delegation_id, leg_id, merge_status, workspace_relpath, created_at, completed_at) VALUES (
		'job-complete-missing-base', 'proj-1', 'sess-1', 'child-8', 'implementer', '{"mode":"write","base_overlay_id":"no-such-base"}',
		'finished child whose base is missing', 'complete', 'local', NULL, '', '', NULL, NULL,
		'pending', 'worker-branches/job-complete-missing-base', '2026-01-01T00:01:37Z', '2026-01-01T00:01:38Z'
	);

	INSERT INTO delegation_legs VALUES
		('leg-a', 'del-legs', 'First title', 'pending', '', '["pkg/a.go"]', '["job:complete"]', '', 'implementer', '', '2026-01-01T00:02:01Z', '', ''),
		('leg-b', 'del-legs', 'Second title', 'held', '["leg-a"]', 'not-json', '[]', 'Implement second leg', '', '', '2026-01-01T00:02:02Z', '', ''),
		('leg-done', 'del-legs', 'Done title', 'complete', 'invalid', '[]', '[]', 'Done prompt', 'surveyor', '', '2026-01-01T00:02:03Z', '2026-01-01T00:02:04Z', '2026-01-01T00:02:05Z');
`

func TestWorkerRecordsMigratesDelegationsAndLegDependencies(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open memory sqlite", err)
	t.Cleanup(func() { _ = database.Close() })
	database.SetMaxOpenConns(1)

	_, err = database.Exec(storeWithDelegations)
	testutil.FailErr(t, "seed legacy worker and delegation fixture", err)

	part := WorkerRecords()
	writes, err := part.Writes(t.Context(), database, 0)
	testutil.FailErr(t, "estimate worker record writes", err)
	if writes == 0 {
		t.Fatal("expected positive write bound")
	}

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin migration tx", err)
	defer func() { _ = tx.Rollback() }()

	testutil.FailErr(t, "apply WorkerRecords", part.Apply(t.Context(), tx))
	testutil.FailErr(t, "validate WorkerRecords", part.Validate(t.Context(), tx))
	testutil.FailErr(t, "commit migration tx", tx.Commit())

	var workerCount, depCount int
	testutil.FailErr(t, "count migrated workers", database.QueryRow(`SELECT COUNT(*) FROM workers`).Scan(&workerCount))
	if workerCount != 12 {
		t.Fatalf("migrated workers = %d, want 12", workerCount)
	}
	testutil.FailErr(t, "count migrated dependencies", database.QueryRow(`SELECT COUNT(*) FROM worker_dependencies`).Scan(&depCount))
	if depCount != 4 {
		t.Fatalf("migrated dependencies = %d, want 4", depCount)
	}
	var baseDeps int
	testutil.FailErr(t, "count migrated base dependencies", database.QueryRow(`SELECT COUNT(*) FROM worker_dependencies WHERE dependency_key = 'base' AND base_result_id = 'res-bound'`).Scan(&baseDeps))
	if baseDeps != 3 {
		t.Fatalf("migrated base dependencies = %d, want 3", baseDeps)
	}
	// Waiting read child keeps waiting status and receives its base dependency.
	var readWaitStatus string
	testutil.FailErr(t, "read job-stacked-read-wait status", database.QueryRow(`SELECT status FROM worker_jobs WHERE id = 'job-stacked-read-wait'`).Scan(&readWaitStatus))
	if readWaitStatus != "waiting" {
		t.Fatalf("job-stacked-read-wait status = %q, want waiting", readWaitStatus)
	}
	// Finished child whose base is missing keeps complete/pending (not failed).
	var finStatus, finMerge string
	testutil.FailErr(t, "read job-complete-missing-base", database.QueryRow(`SELECT status, merge_status FROM worker_jobs WHERE id = 'job-complete-missing-base'`).Scan(&finStatus, &finMerge))
	if finStatus != "complete" || finMerge != "pending" {
		t.Fatalf("job-complete-missing-base = (%q, %q), want (complete, pending)", finStatus, finMerge)
	}

	assertUpgradeFailedJobs(t, database)
}

func assertUpgradeFailedJobs(t *testing.T, database *sql.DB) {
	t.Helper()
	for _, tc := range []struct {
		jobID   string
		wantErr string
	}{
		{jobID: "job-stacked-missing", wantErr: "stacked base unavailable during upgrade"},
		{jobID: "job-bad-scope", wantErr: "scope unreadable during upgrade"},
	} {
		var status, errText string
		testutil.FailErr(t, "read failed job "+tc.jobID, database.QueryRow(`SELECT status, COALESCE(error, '') FROM worker_jobs WHERE id = ?`, tc.jobID).Scan(&status, &errText))
		if status != "failed" || errText != tc.wantErr {
			t.Fatalf("%s after upgrade = (status=%q, error=%q), want (failed, %q)", tc.jobID, status, errText, tc.wantErr)
		}
	}
	var consumerLeg, producerLeg string
	testutil.FailErr(t, "read dependency edge direction", database.QueryRow(`
		SELECT cw.leg_id, pw.leg_id
		FROM worker_dependencies d
		JOIN workers cw ON cw.id = d.worker_id
		JOIN workers pw ON pw.id = d.producer_worker_id`).Scan(&consumerLeg, &producerLeg))
	if consumerLeg != "leg-b" || producerLeg != "leg-a" {
		t.Fatalf("dependency edge = (%q -> %q), want (leg-b -> leg-a)", consumerLeg, producerLeg)
	}
}

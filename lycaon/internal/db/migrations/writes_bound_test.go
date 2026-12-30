package migrations

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkerHoldReasonsBoundsItsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	database, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	_, err = database.ExecContext(t.Context(), `
		PRAGMA journal_mode = WAL;
		PRAGMA wal_autocheckpoint = 0;
		CREATE TABLE workflow_runs (
			id TEXT PRIMARY KEY,
			status TEXT NOT NULL
		) STRICT;
		CREATE TABLE worker_jobs (
			id TEXT PRIMARY KEY,
			workflow_run_id TEXT NOT NULL,
			status TEXT NOT NULL,
			result_json TEXT NOT NULL DEFAULT '',
			cancel_requested_at TEXT
		) STRICT;
		CREATE INDEX idx_worker_jobs_status ON worker_jobs(status, workflow_run_id);
		WITH RECURSIVE r(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM r WHERE i < 500)
		INSERT INTO workflow_runs SELECT 'run-' || i, 'paused' FROM r;
		WITH RECURSIVE j(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM j WHERE i < 4000)
		INSERT INTO worker_jobs
		SELECT 'job-' || i, 'run-' || ((i % 500) + 1), 'held',
			'{"status":"needs_decision","detail":"' || hex(zeroblob(256)) || '"}', NULL
		FROM j;
		PRAGMA wal_checkpoint(TRUNCATE);`)
	testutil.FailErr(t, "seed held jobs", err)

	part := WorkerHoldReasons()
	bound, err := part.Writes(t.Context(), database, 0)
	testutil.FailErr(t, "bound writes", err)
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "apply", part.Apply(t.Context(), tx))
	testutil.FailErr(t, "commit", tx.Commit())
	wal, err := os.Stat(path + "-wal")
	testutil.FailErr(t, "stat log", err)
	if written := uint64(wal.Size()); written == 0 || written > bound {
		t.Fatalf("WorkerHoldReasons wrote %d bytes, bound is %d", written, bound)
	}
}

func TestWorkflowPausedChildIDBoundsItsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	database, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	_, err = database.ExecContext(t.Context(), `
		PRAGMA journal_mode = WAL;
		PRAGMA wal_autocheckpoint = 0;
		CREATE TABLE workflow_runs (
			id TEXT PRIMARY KEY,
			parent_run_id TEXT,
			status TEXT NOT NULL,
			vars_json TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT ''
		) STRICT;
		CREATE INDEX idx_workflow_runs_parent ON workflow_runs(parent_run_id, created_at);
		WITH RECURSIVE p(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM p WHERE i < 6000)
		INSERT INTO workflow_runs
		SELECT 'parent-' || i, NULL, 'paused_on_child',
			'{"note":"' || hex(zeroblob(96)) || '"}', '2026-01-01T00:00:00Z'
		FROM p;
		WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 6000)
		INSERT INTO workflow_runs
		SELECT 'child-' || i, 'parent-' || i, 'running', '{}', '2026-01-01T00:00:01Z'
		FROM c;
		PRAGMA wal_checkpoint(TRUNCATE);`)
	testutil.FailErr(t, "seed paused parents", err)

	part := WorkflowPausedChildID()
	bound, err := part.Writes(t.Context(), database, 0)
	testutil.FailErr(t, "bound writes", err)
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "apply", part.Apply(t.Context(), tx))
	testutil.FailErr(t, "commit", tx.Commit())
	wal, err := os.Stat(path + "-wal")
	testutil.FailErr(t, "stat log", err)
	if written := uint64(wal.Size()); written == 0 || written > bound {
		t.Fatalf("WorkflowPausedChildID wrote %d bytes, bound is %d", written, bound)
	}
}

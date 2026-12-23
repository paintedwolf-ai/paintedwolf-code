package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func readParentGen(t *testing.T, ctx context.Context, store *Store, parentID string) int64 {
	t.Helper()
	gen, err := New(store).GetWorkerParentGeneration(ctx, parentID)
	testutil.FailErr(t, "GetWorkerParentGeneration", err)
	return gen
}

func assertGenBumped(t *testing.T, label string, before, after int64) int64 {
	t.Helper()
	if after <= before {
		t.Fatalf("%s: expected generation to advance strictly, before=%d after=%d", label, before, after)
	}
	return after
}

// TestWorkerParentGenerationsMonotonicMutations verifies every relevant worker
// store mutation bumps the parent's durable monotonic generation in the same
// transaction, initial zero for existing parents, rollback atomicity, and clean
// cascade delete when the parent session is removed.
func TestWorkerParentGenerationsMonotonicMutations(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "Open", err)
	defer func() { _ = store.Close() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = store.ExecContext(ctx, `INSERT INTO projects(id, name, last_opened_at, created_at, roots_generation) VALUES('p1', 'proj', ?, ?, 0)`, now, now)
	testutil.FailErr(t, "seed project", err)
	_, err = store.ExecContext(ctx, `INSERT INTO sessions(id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode) VALUES('parent-1', 'p1', (SELECT id FROM people WHERE role = 'owner' LIMIT 1), 'build', 'idle', ?, ?, ?, 'parent-1', 'agent')`, now, now, now)
	testutil.FailErr(t, "seed parent", err)
	_, err = store.ExecContext(ctx, `INSERT INTO sessions(id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode) VALUES('child-1', 'p1', (SELECT id FROM people WHERE role = 'owner' LIMIT 1), 'build', 'idle', 'parent-1', ?, ?, ?, 'parent-1', NULL)`, now, now, now)
	testutil.FailErr(t, "seed child", err)

	// Existing parent starts at generation 0.
	gen := readParentGen(t, ctx, store, "parent-1")
	if gen != 0 {
		t.Fatalf("initial generation = %d, want 0", gen)
	}

	// 1. Worker admission (workers INSERT) increments to 1.
	_, err = store.ExecContext(ctx,
		`INSERT INTO workers(id, project_id, session_id, name, child_session_id, agent_type, scope_mode, operation_id, created_at, updated_at) VALUES('w1', 'p1', 'parent-1', 'alpha', 'child-1', 'implementer', 'write', 'op-w1', ?, ?)`,
		now, now)
	testutil.FailErr(t, "insert worker", err)
	gen = assertGenBumped(t, "workers INSERT", gen, readParentGen(t, ctx, store, "parent-1"))

	// 2. Job admission (worker_jobs INSERT).
	_, err = store.ExecContext(ctx,
		`INSERT INTO worker_jobs(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at) VALUES('j1', 'p1', 'parent-1', 'child-1', 'implementer', 'pending', 'p', 'b', ?)`,
		now)
	testutil.FailErr(t, "insert worker_jobs", err)
	gen = assertGenBumped(t, "worker_jobs INSERT", gen, readParentGen(t, ctx, store, "parent-1"))

	// 3. Round admission (worker_rounds INSERT).
	_, err = store.ExecContext(ctx,
		`INSERT INTO worker_rounds(worker_id, ordinal, job_id, execution_target, operation_id, created_at) VALUES('w1', 1, 'j1', 'local', 'op-r1', ?)`,
		now)
	testutil.FailErr(t, "insert worker_rounds", err)
	gen = assertGenBumped(t, "worker_rounds INSERT", gen, readParentGen(t, ctx, store, "parent-1"))

	// 4. Job status transitions: claim (running), park (waiting), resume (running), hold (held), terminal (complete).
	for _, st := range []string{"running", "waiting", "running", "held", "complete"} {
		_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET status = ? WHERE id = 'j1'`, st)
		testutil.FailErr(t, "update status "+st, err)
		gen = assertGenBumped(t, "worker_jobs status->"+st, gen, readParentGen(t, ctx, store, "parent-1"))
	}

	// 5. Overlay transition (worker_jobs merge_status).
	_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'pending' WHERE id = 'j1'`)
	testutil.FailErr(t, "update merge_status", err)
	gen = assertGenBumped(t, "worker_jobs merge_status", gen, readParentGen(t, ctx, store, "parent-1"))

	// 6. Terminal result publish (worker_results INSERT).
	_, err = store.ExecContext(ctx, `INSERT INTO worker_results(id, worker_job_id, status, created_at) VALUES('res1', 'j1', 'complete', ?)`, now)
	testutil.FailErr(t, "insert worker_results", err)
	gen = assertGenBumped(t, "worker_results INSERT", gen, readParentGen(t, ctx, store, "parent-1"))

	// 7. Outcome delivery consume (worker_outcome_deliveries INSERT).
	_, err = store.ExecContext(ctx, `INSERT INTO worker_outcome_deliveries(worker_job_id, delivered_at) VALUES('j1', ?)`, now)
	testutil.FailErr(t, "insert worker_outcome_deliveries", err)
	gen = assertGenBumped(t, "worker_outcome_deliveries INSERT", gen, readParentGen(t, ctx, store, "parent-1"))

	// 8. What settlement records about a round, then settlement itself.
	for _, change := range []struct{ label, query string }{
		{"worker_rounds next_refused", `UPDATE worker_rounds SET next_refused = 'results_waiting' WHERE job_id = 'j1'`},
		{"worker_rounds next_round", `UPDATE worker_rounds SET next_round = 2 WHERE job_id = 'j1'`},
	} {
		_, err = store.ExecContext(ctx, change.query)
		testutil.FailErr(t, change.label, err)
		gen = assertGenBumped(t, change.label, gen, readParentGen(t, ctx, store, "parent-1"))
	}
	_, err = store.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = 'chk1' WHERE worker_id = 'w1' AND ordinal = 1`, now)
	testutil.FailErr(t, "settle worker_rounds", err)
	gen = assertGenBumped(t, "worker_rounds settled_at", gen, readParentGen(t, ctx, store, "parent-1"))

	// 9. Decision created & answered (worker_decisions INSERT / DELETE).
	_, err = store.ExecContext(ctx, `INSERT INTO worker_decisions(child_session_id, job_id, decision_json, created_at) VALUES('child-1', 'j1', '{}', ?)`, now)
	testutil.FailErr(t, "insert worker_decisions", err)
	gen = assertGenBumped(t, "worker_decisions INSERT", gen, readParentGen(t, ctx, store, "parent-1"))
	_, err = store.ExecContext(ctx, `DELETE FROM worker_decisions WHERE child_session_id = 'child-1'`)
	testutil.FailErr(t, "delete worker_decisions", err)
	gen = assertGenBumped(t, "worker_decisions DELETE", gen, readParentGen(t, ctx, store, "parent-1"))

	// 10. Accounting & overlay disposition (worker_result_dispositions INSERT / UPDATE).
	_, err = store.ExecContext(ctx, `INSERT INTO worker_result_dispositions(result_id, worker_id) VALUES('res1', 'w1')`)
	testutil.FailErr(t, "insert disposition", err)
	gen = assertGenBumped(t, "worker_result_dispositions INSERT", gen, readParentGen(t, ctx, store, "parent-1"))
	_, err = store.ExecContext(ctx, `UPDATE worker_result_dispositions SET accounted_operation_id = 'op-acc', accounted_at = ? WHERE result_id = 'res1'`, now)
	testutil.FailErr(t, "account for result", err)
	gen = assertGenBumped(t, "worker_result_dispositions accounted_at", gen, readParentGen(t, ctx, store, "parent-1"))
	_, err = store.ExecContext(ctx, `UPDATE worker_result_dispositions SET change_state = 'shelved', change_operation_id = 'op-sh', shelve_reason = 'later', changed_at = ? WHERE result_id = 'res1'`, now)
	testutil.FailErr(t, "update disposition", err)
	gen = assertGenBumped(t, "worker_result_dispositions UPDATE", gen, readParentGen(t, ctx, store, "parent-1"))

	// 11. Child approval checkpoint pending & resolved (checkpoints INSERT / UPDATE).
	_, err = store.ExecContext(ctx, `INSERT INTO checkpoints(id, session_id, project_id, kind, status, created_at) VALUES('cp1', 'child-1', 'p1', 'tool_approval', 'pending', ?)`, now)
	testutil.FailErr(t, "insert pending checkpoint", err)
	gen = assertGenBumped(t, "checkpoints INSERT pending", gen, readParentGen(t, ctx, store, "parent-1"))
	_, err = store.ExecContext(ctx, `UPDATE checkpoints SET status = 'approved', resolved_at = ?, resolved_by = 'policy' WHERE id = 'cp1'`, now)
	testutil.FailErr(t, "resolve checkpoint", err)
	gen = assertGenBumped(t, "checkpoints UPDATE resolved", gen, readParentGen(t, ctx, store, "parent-1"))

	// 12. Worker closed (workers UPDATE closed_at).
	_, err = store.ExecContext(ctx, `UPDATE workers SET closed_at = ?, closed_reason = 'done' WHERE id = 'w1'`, now)
	testutil.FailErr(t, "close worker", err)
	gen = assertGenBumped(t, "workers closed_at", gen, readParentGen(t, ctx, store, "parent-1"))

	// 13. Every column a coordinator reading takes from stopping and its bounds
	// makes a held reading stale when it changes.
	for _, change := range []struct{ label, query string }{
		{"workers results_ahead", `UPDATE workers SET results_ahead = results_ahead + 1 WHERE id = 'w1'`},
		{"workers stop_requested_at", `UPDATE workers SET stop_requested_at = '2026-01-02T03:04:05Z' WHERE id = 'w1'`},
		{"workers stop_requested_seq", `UPDATE workers SET stop_requested_seq = 7 WHERE id = 'w1'`},
		{"workers stopped_by_coordinator", `UPDATE workers SET stopped_by_coordinator = 1 WHERE id = 'w1'`},
	} {
		_, err = store.ExecContext(ctx, change.query)
		testutil.FailErr(t, change.label, err)
		gen = assertGenBumped(t, change.label, gen, readParentGen(t, ctx, store, "parent-1"))
	}

	// 14. Transaction rollback must not leak a generation bump.
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "BeginTx", err)
	_, err = tx.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'rejected' WHERE id = 'j1'`)
	testutil.FailErr(t, "update in tx", err)
	testutil.FailErr(t, "Rollback", tx.Rollback())
	if got := readParentGen(t, ctx, store, "parent-1"); got != gen {
		t.Fatalf("rollback leaked generation: got %d want %d", got, gen)
	}

	// 15. Deleting the parent session cascades cleanly with no FK trigger error.
	_, err = store.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'parent-1'`)
	testutil.FailErr(t, "cascade delete parent session", err)
	if got := readParentGen(t, ctx, store, "parent-1"); got != 0 {
		t.Fatalf("after cascade delete generation = %d, want 0", got)
	}
}

// TestWorkerParentGenerationsUpgradeFromReleasedRevision4 verifies that a
// released revision-4 store upgrades cleanly to revision 5, reads existing
// parent sessions as generation 0, and increments to 1 on the first mutation.
func TestWorkerParentGenerationsUpgradeFromReleasedRevision4(t *testing.T) {
	ctx := t.Context()
	if SchemaVersion != 5 {
		t.Fatalf("SchemaVersion = %d, want 5", SchemaVersion)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.3-rc1", "store.db"))
	testutil.FailErr(t, "read revision-4 fixture", err)
	testutil.FailErr(t, "write revision-4 copy", os.WriteFile(path, raw, 0600))

	testutil.FailErr(t, "UpgradeStaged", UpgradeStaged(ctx, path))
	store, err := Open(path)
	testutil.FailErr(t, "Open upgraded store", err)
	defer func() { _ = store.Close() }()

	var existingSession, projectID string
	err = store.QueryRowContext(ctx, `SELECT id, project_id FROM sessions LIMIT 1`).Scan(&existingSession, &projectID)
	testutil.FailErr(t, "select existing session", err)

	if gen := readParentGen(t, ctx, store, existingSession); gen != 0 {
		t.Fatalf("upgraded existing parent generation = %d, want 0", gen)
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = store.ExecContext(ctx,
		`INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at) VALUES('upg-job-1', ?, ?, 'path-explorer', 'pending', 'p', 'b', ?)`,
		projectID, existingSession, now)
	testutil.FailErr(t, "first mutation on upgraded parent", err)

	if gen := readParentGen(t, ctx, store, existingSession); gen != 1 {
		t.Fatalf("first mutation generation = %d, want 1", gen)
	}
}

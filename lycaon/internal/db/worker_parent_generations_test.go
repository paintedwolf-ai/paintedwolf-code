package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

	// 8. Round settlement (worker_rounds UPDATE settled_at).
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
	_, err = store.ExecContext(ctx, `INSERT INTO worker_result_dispositions(result_id, worker_id, accounted_operation_id, accounted_at) VALUES('res1', 'w1', 'op-acc', ?)`, now)
	testutil.FailErr(t, "insert disposition", err)
	gen = assertGenBumped(t, "worker_result_dispositions INSERT", gen, readParentGen(t, ctx, store, "parent-1"))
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

	// 13. Transaction rollback must not leak a generation bump.
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "BeginTx", err)
	_, err = tx.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'rejected' WHERE id = 'j1'`)
	testutil.FailErr(t, "update in tx", err)
	testutil.FailErr(t, "Rollback", tx.Rollback())
	if got := readParentGen(t, ctx, store, "parent-1"); got != gen {
		t.Fatalf("rollback leaked generation: got %d want %d", got, gen)
	}

	// 14. Deleting the parent session cascades cleanly with no FK trigger error.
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

// TestWorkerRoundsSettledOnceForbidsMutatingEveryOtherColumn checks dynamically
// over PRAGMA table_info(worker_rounds) that while a settled round has an empty
// checkpoint_id, no other column may change in the same UPDATE, on both a fresh
// schema and an upgraded revision-4 database.
func TestWorkerRoundsSettledOnceForbidsMutatingEveryOtherColumn(t *testing.T) {
	ctx := t.Context()
	openCases := map[string]func(t *testing.T) *Store{
		"fresh": func(t *testing.T) *Store {
			store, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
			testutil.FailErr(t, "Open fresh", err)
			t.Cleanup(func() { _ = store.Close() })
			return store
		},
		"upgraded": func(t *testing.T) *Store {
			path := filepath.Join(t.TempDir(), "upgraded.db")
			raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.3-rc1", "store.db"))
			testutil.FailErr(t, "read revision-4 fixture", err)
			testutil.FailErr(t, "write revision-4 copy", os.WriteFile(path, raw, 0o600))
			testutil.FailErr(t, "UpgradeStaged", UpgradeStaged(ctx, path))
			store, err := Open(path)
			testutil.FailErr(t, "Open upgraded", err)
			t.Cleanup(func() { _ = store.Close() })
			return store
		},
	}

	for name, openStore := range openCases {
		t.Run(name, func(t *testing.T) {
			store := openStore(t)
			now := time.Now().UTC().Format(time.RFC3339Nano)
			_, err := store.ExecContext(ctx, `INSERT INTO projects(id, name, last_opened_at, created_at, roots_generation) VALUES('p-imm', 'Imm', ?, ?, 0)`, now, now)
			testutil.FailErr(t, "insert project", err)
			_, err = store.ExecContext(ctx, `INSERT INTO sessions(id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at, root_session_id, mode) VALUES('s-imm', 'p-imm', (SELECT id FROM people WHERE role = 'owner' LIMIT 1), 'build', 'idle', ?, ?, ?, 's-imm', 'agent')`, now, now, now)
			testutil.FailErr(t, "insert session", err)
			_, err = store.ExecContext(ctx, `INSERT INTO workers(id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at) VALUES('w-imm', 'p-imm', 's-imm', 'w1', 'implementer', 'write', 'op-w1', ?, ?)`, now, now)
			testutil.FailErr(t, "insert worker", err)
			_, err = store.ExecContext(ctx, `INSERT INTO workers(id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at) VALUES('w-imm-2', 'p-imm', 's-imm', 'w2', 'implementer', 'write', 'op-w2', ?, ?)`, now, now)
			testutil.FailErr(t, "insert worker 2", err)
			_, err = store.ExecContext(ctx, `INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at) VALUES('j-imm', 'p-imm', 's-imm', 'implementer', 'canceled', 'p', 'b', ?)`, now)
			testutil.FailErr(t, "insert job", err)
			_, err = store.ExecContext(ctx, `INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at) VALUES('j-imm-2', 'p-imm', 's-imm', 'implementer', 'canceled', 'p', 'b', ?)`, now)
			testutil.FailErr(t, "insert job 2", err)
			_, err = store.ExecContext(ctx, `
				INSERT INTO worker_rounds(worker_id, ordinal, job_id, instruction_first_seq, instruction_last_seq, execution_target, review_subject_json, operation_id, created_at, settled_at, checkpoint_id, brief)
				VALUES('w-imm', 1, 'j-imm', 1, 2, 'local', '{}', 'op-1', ?, ?, '', 'initial brief')`, now, now)
			testutil.FailErr(t, "insert settled round", err)

			rows, err := store.QueryContext(ctx, `PRAGMA table_info(worker_rounds)`)
			testutil.FailErr(t, "pragma table_info", err)
			defer func() { _ = rows.Close() }()
			var cols []string
			for rows.Next() {
				var cid int
				var colName, colType string
				var notNull, pk int
				var dflt any
				testutil.FailErr(t, "scan table_info", rows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk))
				cols = append(cols, colName)
			}
			testutil.FailErr(t, "rows err", rows.Err())

			altValues := map[string]any{
				"worker_id":             "w-imm-2",
				"ordinal":               2,
				"job_id":                "j-imm-2",
				"instruction_first_seq": 2,
				"instruction_last_seq":  3,
				"execution_target":      "runner",
				"review_subject_json":   `{"changed":true}`,
				"operation_id":          "op-2",
				"created_at":            "2099-01-01T00:00:00Z",
				"settled_at":            "2099-01-01T00:00:00Z",
				"brief":                 "mutated brief",
			}

			for _, col := range cols {
				if col == "checkpoint_id" {
					continue
				}
				alt, ok := altValues[col]
				if !ok {
					t.Fatalf("new worker_rounds column %q has no immutability test value; add it to worker_rounds_settled_once and altValues", col)
				}
				stmt := fmt.Sprintf(`UPDATE worker_rounds SET checkpoint_id = 'cp-1', %s = ? WHERE worker_id = 'w-imm' AND ordinal = 1`, col)
				_, err := store.ExecContext(ctx, stmt, alt)
				if err == nil || !strings.Contains(err.Error(), "a settled round is immutable") {
					t.Fatalf("mutating %s alongside checkpoint_id: got err=%v, want immutable trigger error", col, err)
				}
			}

			// Changing only checkpoint_id from '' to non-empty succeeds once.
			_, err = store.ExecContext(ctx, `UPDATE worker_rounds SET checkpoint_id = 'cp-1' WHERE worker_id = 'w-imm' AND ordinal = 1`)
			testutil.FailErr(t, "set checkpoint_id once", err)
			// A second checkpoint_id change is rejected.
			if _, err := store.ExecContext(ctx, `UPDATE worker_rounds SET checkpoint_id = 'cp-2' WHERE worker_id = 'w-imm' AND ordinal = 1`); err == nil || !strings.Contains(err.Error(), "a settled round is immutable") {
				t.Fatalf("second checkpoint_id update: got err=%v, want immutable trigger error", err)
			}
		})
	}
}

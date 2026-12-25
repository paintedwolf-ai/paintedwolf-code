package app

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

type countingDBHandle struct {
	db.Handle
	queries atomic.Int64
	byName  map[string]int
}

func newCountingDBHandle(h db.Handle) *countingDBHandle {
	return &countingDBHandle{Handle: h, byName: map[string]int{}}
}

func (c *countingDBHandle) record(query string) {
	c.queries.Add(1)
	name := firstSQLComment(query)
	c.byName[name]++
}

func firstSQLComment(query string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(query), "\n")
	return strings.TrimSpace(line)
}

func (c *countingDBHandle) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.record(query)
	return c.Handle.QueryContext(ctx, query, args...)
}

func (c *countingDBHandle) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.record(query)
	return c.Handle.QueryRowContext(ctx, query, args...)
}

func (c *countingDBHandle) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.record(query)
	return c.Handle.ExecContext(ctx, query, args...)
}

func seedSettledDeliveredWorkers(t *testing.T, store *db.Store, count int, includeOpen, includePendingToLand bool) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	prepRoot := t.TempDir()

	for i := range count {
		wID := fmt.Sprintf("w-settled-%03d", i)
		cID := fmt.Sprintf("child-settled-%03d", i)
		jID := fmt.Sprintf("job-settled-%03d", i)
		rID := fmt.Sprintf("res-settled-%03d", i)
		testdbseed.InsertChildSession(t, store, cID, "coord-1")
		_, err := store.ExecContext(ctx, `
			INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, child_session_id, next_round_ordinal, created_at, updated_at)
			VALUES (?, ?, 'coord-1', ?, 'implementer', 'write', ?, 2, ?, ?)`,
			wID, testdbseed.DefaultProjectID, wID, cID, now, now)
		testutil.FailErr(t, "insert settled worker", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, merge_status, prompt, brief, workspace_key, workspace_root, scope_json, result_json, created_at)
			VALUES (?, ?, 'coord-1', ?, 'implementer', 'complete', 'merged', 'work', 'work', ?, ?, '{"mode":"write"}', '{"status":"complete"}', ?)`,
			jID, testdbseed.DefaultProjectID, cID, "ws-"+wID, prepRoot, now)
		testutil.FailErr(t, "insert settled job", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id, brief, started_by)
			VALUES (?, 1, ?, 'local', ?, ?, ?, ?, 'work', 'dispatch')`,
			wID, jID, "op-"+wID, now, now, "cp-"+wID)
		testutil.FailErr(t, "insert settled round", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_results (id, worker_job_id, project_id, parent_session_id, child_session_id, agent_type, status, summary, created_at)
			VALUES (?, ?, ?, 'coord-1', ?, 'implementer', 'complete', 'done', ?)`,
			rID, jID, testdbseed.DefaultProjectID, cID, now)
		testutil.FailErr(t, "insert settled result", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_at, change_state, changed_at)
			VALUES (?, ?, ?, 'merged', ?)`,
			rID, wID, now, now)
		testutil.FailErr(t, "insert settled disposition", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES (?, ?)`,
			jID, now)
		testutil.FailErr(t, "insert settled delivery", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_workspace_preparations (worker_id, generation, preparation_ref, binding_generation, operation_id, created_at)
			VALUES (?, 1, ?, 1, ?, ?)`,
			wID, prepRoot, "prep-"+wID, now)
		testutil.FailErr(t, "insert settled preparation", err)
	}

	if includeOpen {
		wID, cID, jID := "w-open-1", "child-open-1", "job-open-1"
		testdbseed.InsertChildSession(t, store, cID, "coord-1")
		_, err := store.ExecContext(ctx, `
			INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, child_session_id, next_round_ordinal, created_at, updated_at)
			VALUES (?, ?, 'coord-1', ?, 'implementer', 'write', ?, 2, ?, ?)`,
			wID, testdbseed.DefaultProjectID, wID, cID, now, now)
		testutil.FailErr(t, "insert open worker", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, workspace_key, workspace_root, scope_json, created_at)
			VALUES (?, ?, 'coord-1', ?, 'implementer', 'running', 'work', 'work', 'ws-open', ?, '{"mode":"write"}', ?)`,
			jID, testdbseed.DefaultProjectID, cID, prepRoot, now)
		testutil.FailErr(t, "insert open job", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief, started_by)
			VALUES (?, 1, ?, 'local', 'op-open', ?, 'work', 'dispatch')`,
			wID, jID, now)
		testutil.FailErr(t, "insert open round", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_workspace_preparations (worker_id, generation, preparation_ref, binding_generation, operation_id, created_at)
			VALUES (?, 1, ?, 1, 'prep-open', ?)`,
			wID, prepRoot, now)
		testutil.FailErr(t, "insert open preparation", err)
	}

	if includePendingToLand {
		wID, cID, jID, rID := "w-pending-land-1", "child-pending-land-1", "job-pending-land-1", "res-pending-land-1"
		testdbseed.InsertChildSession(t, store, cID, "coord-1")
		_, err := store.ExecContext(ctx, `
			INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, child_session_id, next_round_ordinal, created_at, updated_at)
			VALUES (?, ?, 'coord-1', ?, 'implementer', 'write', ?, 2, ?, ?)`,
			wID, testdbseed.DefaultProjectID, wID, cID, now, now)
		testutil.FailErr(t, "insert pending-land worker", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, merge_status, prompt, brief, workspace_key, workspace_root, scope_json, result_json, created_at)
			VALUES (?, ?, 'coord-1', ?, 'implementer', 'complete', 'pending', 'work', 'work', 'ws-pending-land', ?, '{"mode":"write"}', '{"status":"complete"}', ?)`,
			jID, testdbseed.DefaultProjectID, cID, prepRoot, now)
		testutil.FailErr(t, "insert pending-land job", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id, brief, started_by)
			VALUES (?, 1, ?, 'local', 'op-pending-land', ?, ?, 'cp-pending-land', 'work', 'dispatch')`,
			wID, jID, now, now)
		testutil.FailErr(t, "insert pending-land round", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_results (id, worker_job_id, project_id, parent_session_id, child_session_id, agent_type, status, summary, created_at)
			VALUES (?, ?, ?, 'coord-1', ?, 'implementer', 'complete', 'done', ?)`,
			rID, jID, testdbseed.DefaultProjectID, cID, now)
		testutil.FailErr(t, "insert pending-land result", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_at, change_state, changed_at)
			VALUES (?, ?, ?, '', ?)`,
			rID, wID, now, now)
		testutil.FailErr(t, "insert pending-land disposition", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES (?, ?)`,
			jID, now)
		testutil.FailErr(t, "insert pending-land delivery", err)
		_, err = store.ExecContext(ctx, `
			INSERT INTO worker_workspace_preparations (worker_id, generation, preparation_ref, binding_generation, operation_id, created_at)
			VALUES (?, 1, ?, 1, 'prep-pending-land', ?)`,
			wID, prepRoot, now)
		testutil.FailErr(t, "insert pending-land preparation", err)
	}
}

func TestWorkersIdleScalingBaseline(t *testing.T) {
	ctx := t.Context()
	for _, n := range []int{1, 20, 200} {
		t.Run(fmt.Sprintf("settled=%d", n), func(t *testing.T) {
			store := openHostRecordsTestDB(t)
			seedSettledDeliveredWorkers(t, store, n, false, false)

			counter := newCountingDBHandle(store)
			start := time.Now()
			idle, err := workerCycleIsIdle(ctx, counter, "coord-1")
			elapsed := time.Since(start)
			testutil.FailErr(t, "workerCycleIsIdle", err)
			if !idle {
				t.Fatalf("workerCycleIsIdle(settled=%d) = false, want true", n)
			}

			var readinessCalls int
			tasks := worker.NewTaskReads(store)
			reader := workerops.NewReader(workerrecords.New(store), tasks, decisions.NewSQL(store), nil, nil)
			_, err = workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
				ProjectID:            testdbseed.DefaultProjectID,
				CoordinatorSessionID: "coord-1",
				WorkerEnabled:        true,
				Ledger:               tasks,
				Facts: workeroutcomes.WorkerFactsPort{
					Records:   reader.Records,
					Decisions: reader.Decisions,
					Readiness: func(ctx context.Context, actor workerrecords.Actor, workerID string) (bool, error) {
						readinessCalls++
						return reader.Readiness(ctx, actor, workerID)
					},
				},
			})
			testutil.FailErr(t, "ReadParent", err)

			type kv struct {
				k string
				v int
			}
			var top []kv
			for k, v := range counter.byName {
				top = append(top, kv{k, v})
			}
			sort.Slice(top, func(i, j int) bool { return top[i].v > top[j].v })
			var parts []string
			for i := 0; i < len(top) && i < 8; i++ {
				parts = append(parts, fmt.Sprintf("%s=%d", top[i].k, top[i].v))
			}
			t.Logf("settled=%d: elapsed=%v sql_statements=%d readiness_file_checks=%d top_sql=[%s]",
				n, elapsed, counter.queries.Load(), readinessCalls, strings.Join(parts, ", "))
		})
	}
}

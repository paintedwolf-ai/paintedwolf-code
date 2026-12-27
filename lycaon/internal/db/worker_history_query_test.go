package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A page limit on the outer query does not bound the work of assembling
// a joined view. Check the reads inside the plan as well as the first seek.
func TestWorkerHistoryUsesScopedSeeks(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	testutil.FailErr(t, "open worker history", err)
	t.Cleanup(func() { _ = store.Close() })

	for _, tc := range []struct {
		name, query, key string
		args             []any
	}{
		{"job", readWorkerRoundByJob, "job_id", []any{"job"}},
		{"wire", getWorkerRoundWireByJob, "job_id", []any{"job"}},
		{"history", listWorkerRounds, "worker_id", []any{"worker"}},
		{"page", listWorkerRoundsBefore, "worker_id", []any{"worker", 100, 20}},
		{"latest", getLatestSettledWorkerResultRound, "worker_id", []any{"worker"}},
		{"previous change", getLatestSettledChangedWorkerRoundBefore, "worker_id", []any{"worker", 100}},
		{"summary", getWorkerStateSummary, "worker_id", []any{"worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			testutil.FailErr(t, "explain worker history", err)
			defer func() { _ = rows.Close() }()
			var plan []string
			var scoped, unbounded bool
			for rows.Next() {
				var id, parent, unused int
				var detail string
				testutil.FailErr(t, "read history plan", rows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
				if strings.HasPrefix(detail, "SEARCH ") && strings.Contains(detail, "("+tc.key+"=?") {
					scoped = true
				}
				if strings.HasPrefix(detail, "SCAN ") || strings.Contains(detail, "TEMP B-TREE") {
					unbounded = true
				}
			}
			testutil.FailErr(t, "finish history plan", rows.Err())
			if !scoped || unbounded {
				t.Fatalf("expected a seek by %s without a scan or sort:\n%s", tc.key, strings.Join(plan, "\n"))
			}
		})
	}
}

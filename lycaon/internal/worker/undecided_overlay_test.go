package worker

import (
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestUndecidedWorkerOverlaysViewMatchesHasUndecidedOverlayAcrossEveryStatus(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "parent-matrix", testdbseed.DefaultProjectID)
	q := NewSQLQueue(store)

	type variant struct {
		name        string
		scopeJSON   string
		relpath     string
		mergeStatus string
		eligible    bool
	}
	variants := []variant{
		{name: "write_folder_pending", scopeJSON: `{"mode":"write","paths":["a.go"]}`, relpath: "worker-branches/b1", mergeStatus: "pending", eligible: true},
		{name: "write_folder_no_changes", scopeJSON: `{"mode":"write","paths":["a.go"]}`, relpath: "worker-branches/b2", mergeStatus: "", eligible: false},
		{name: "read_folder_pending", scopeJSON: `{"mode":"read","paths":["a.go"]}`, relpath: "worker-branches/b3", mergeStatus: "pending", eligible: false},
		{name: "write_no_folder_pending", scopeJSON: `{"mode":"write","paths":["a.go"]}`, relpath: "", mergeStatus: "pending", eligible: false},
	}

	now := timelayout.Format(time.Now().UTC())
	type seeded struct {
		id   string
		want bool
	}
	var cases []seeded
	for _, status := range api.AllWorkerStatusValues() {
		for _, v := range variants {
			id := fmt.Sprintf("job-%s-%s", status, v.name)
			_, err := store.ExecContext(ctx, `
				INSERT INTO worker_jobs (
					id, project_id, parent_session_id, agent_type, status,
					scope_json, workspace_path, workspace_root_id, workspace_relpath,
					merge_status, prompt, brief, created_at
				) VALUES (?, ?, 'parent-matrix', 'implementer', ?, ?, '/repo', 'root-1', ?, ?, 'p', 'b', ?)`,
				id, testdbseed.DefaultProjectID, string(status), v.scopeJSON, v.relpath, v.mergeStatus, now,
			)
			testutil.FailErr(t, "seed "+id, err)
			cases = append(cases, seeded{id: id, want: status.IsTerminal() && v.eligible})
		}
	}

	rows, err := store.QueryContext(ctx, `SELECT id FROM undecided_worker_overlays`)
	testutil.FailErr(t, "query undecided_worker_overlays", err)
	defer func() { _ = rows.Close() }()
	inView := make(map[string]bool)
	for rows.Next() {
		var id string
		testutil.FailErr(t, "scan view id", rows.Scan(&id))
		inView[id] = true
	}
	testutil.FailErr(t, "rows err", rows.Err())

	for _, tc := range cases {
		task, ok := q.reads.Get(tc.id)
		if !ok || task == nil {
			t.Fatalf("Get(%s) missing", tc.id)
		}
		gotMethod := task.HasUndecidedOverlay()
		gotView := inView[tc.id]
		if gotView != tc.want || gotMethod != tc.want {
			t.Errorf("%s: view=%v HasUndecidedOverlay=%v, want %v", tc.id, gotView, gotMethod, tc.want)
		}
	}
}

func TestHeldWaitingWorkerWithSamePathExcludedFromUndecidedOverlays(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, store, "parent-shared", testdbseed.DefaultProjectID)
	q := NewSQLQueue(store)
	now := timelayout.Format(time.Now().UTC())
	scopeJSON := `{"mode":"write","paths":["shared.go"]}`

	for _, row := range []struct {
		id     string
		status api.WorkerStatus
		rel    string
	}{
		{id: "job-finished", status: api.WorkerStatusComplete, rel: "worker-branches/done"},
		{id: "job-waiting", status: api.WorkerStatusHeld, rel: "worker-branches/waiting"},
	} {
		_, err := store.ExecContext(ctx, `
			INSERT INTO worker_jobs (
				id, project_id, parent_session_id, agent_type, status,
				scope_json, workspace_path, workspace_root_id, workspace_relpath,
				merge_status, prompt, brief, created_at
			) VALUES (?, ?, 'parent-shared', 'implementer', ?, ?, '/repo', 'root-1', ?, 'pending', 'p', 'b', ?)`,
			row.id, testdbseed.DefaultProjectID, string(row.status), scopeJSON, row.rel, now,
		)
		testutil.FailErr(t, "seed "+row.id, err)
	}

	finished, ok := q.reads.Get("job-finished")
	if !ok || !finished.HasUndecidedOverlay() {
		t.Fatalf("expected finished worker to have undecided overlay, got ok=%v task=%+v", ok, finished)
	}
	waiting, ok := q.reads.Get("job-waiting")
	if !ok || waiting.HasUndecidedOverlay() {
		t.Fatalf("expected held waiting worker not to have undecided overlay, got ok=%v task=%+v", ok, waiting)
	}

	pending, err := q.reads.ListPendingOverlayPromote(ctx, "parent-shared")
	testutil.FailErr(t, "ListPendingOverlayPromote", err)
	if len(pending) != 1 || pending[0].ID != "job-finished" {
		t.Fatalf("ListPendingOverlayPromote = %+v, want only [job-finished]", pending)
	}

	// BeginWorkerJobMergeApply must refuse the held waiting worker.
	n, err := db.New(store).BeginWorkerJobMergeApply(ctx, db.BeginWorkerJobMergeApplyParams{
		ClaimToken:     db.NullString("tok-1"),
		HeartbeatAt:    db.NullString(now),
		LeaseExpiresAt: db.NullString(now),
		ID:             "job-waiting",
	})
	testutil.FailErr(t, "BeginWorkerJobMergeApply waiting", err)
	if n != 0 {
		t.Fatalf("BeginWorkerJobMergeApply claimed held waiting worker (rows=%d), want 0", n)
	}
}

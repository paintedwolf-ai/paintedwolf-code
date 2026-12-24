package toolcontext

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerLedger struct {
	byParent map[string][]api.WorkerTask
}

func (s stubWorkerLedger) ListBySession(_ context.Context, _, sessionID string, _ ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return s.byParent[sessionID], nil
}

func TestBindWorkerSubtreePopulatesAuthoritativeLineage(t *testing.T) {
	svc := &Service{
		workers: stubWorkerLedger{
			byParent: map[string][]api.WorkerTask{
				"sess-root": {
					{ID: "job-child-a", WorkerRecordID: "w-child-a", ParentSessionID: "sess-root", ChildSessionID: "sess-child-a"},
					{ID: "job-child-b", WorkerRecordID: "w-child-b", ParentSessionID: "sess-root", ChildSessionID: "sess-child-b"},
					// A job no worker record holds names no worker.
					{ID: "job-unrecorded", ParentSessionID: "sess-root"},
				},
				"sess-child-a": {
					{ID: "job-grandchild", WorkerRecordID: "w-grandchild", ParentSessionID: "sess-child-a", ChildSessionID: "sess-grandchild"},
				},
				"sess-unrelated": {
					{ID: "job-other", WorkerRecordID: "w-other", ParentSessionID: "sess-unrelated", ChildSessionID: "sess-other"},
				},
			},
		},
	}
	var tc tools.ToolContext
	if err := svc.bindWorkerSubtree(t.Context(), &api.Session{ID: "sess-root", ProjectID: "p"}, &tc); err != nil {
		t.Fatalf("bindWorkerSubtree: %v", err)
	}
	if tc.Host.SandboxID != "" {
		t.Fatalf("local root SandboxID = %q, want empty", tc.Host.SandboxID)
	}
	wantPairs := map[string]string{
		"w-child-a":    "sess-child-a",
		"w-child-b":    "sess-child-b",
		"w-grandchild": "sess-grandchild",
	}
	if len(tc.Host.ChildWorkerSessions) != len(wantPairs) {
		t.Fatalf("ChildWorkerSessions = %+v, want %+v", tc.Host.ChildWorkerSessions, wantPairs)
	}
	for wid, wantSess := range wantPairs {
		if tc.Host.ChildWorkerSessions[wid] != wantSess {
			t.Fatalf("ChildWorkerSessions[%q] = %q, want %q", wid, tc.Host.ChildWorkerSessions[wid], wantSess)
		}
	}

	// Verify producer-bound paired lineage filters observations accurately:
	// authorized children survive while swapped siblings within the subtree
	// (sess-child-a + w-child-b, sess-child-b + w-child-a) and outside sessions are excluded.
	reach := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-root",
			ChildWorkerSessions: tc.Host.ChildWorkerSessions,
		},
	}
	obsMeta, _ := recordrelations.Lookup(string(recordrelations.Observations))
	makeObs := func(h, sid, wid string) []any {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = h
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		return row
	}
	rows := [][]any{
		makeObs("h-root", "sess-root", ""),
		makeObs("h-child-a", "sess-child-a", "w-child-a"),
		makeObs("h-child-b", "sess-child-b", "w-child-b"),
		makeObs("h-grandchild", "sess-grandchild", "w-grandchild"),
		makeObs("h-swapped-ab", "sess-child-a", "w-child-b"),
		makeObs("h-swapped-ba", "sess-child-b", "w-child-a"),
		makeObs("h-unrelated", "sess-other", "w-other"),
		makeObs("h-foreign-sess-known-worker", "sess-other", "w-child-a"),
	}
	got := reach.FilterRows(recordrelations.Observations, rows, "")
	if len(got) != 4 || got[0][0] != "h-root" || got[1][0] != "h-child-a" || got[2][0] != "h-child-b" || got[3][0] != "h-grandchild" {
		t.Fatalf("producer-bound root filtered = %v, want [h-root h-child-a h-child-b h-grandchild]", got)
	}
}

// A store of an earlier release named no workers. After its upgrade every child
// chat has one, so none of them is missing from its parent's records.
func TestReleasedChildChatsHaveAWorker(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))
	opened, err := db.Open(path)
	testutil.FailErr(t, "open released store", err)
	t.Cleanup(func() { testutil.FailErr(t, "close released store", opened.Close()) })
	rows, err := opened.QueryContext(t.Context(), `SELECT id, parent_session_id, project_id FROM sessions WHERE parent_session_id IS NOT NULL`)
	testutil.FailErr(t, "list child chats", err)
	defer func() { _ = rows.Close() }()
	children := map[string]api.Session{}
	for rows.Next() {
		var child string
		var parent api.Session
		testutil.FailErr(t, "read child chat", rows.Scan(&child, &parent.ID, &parent.ProjectID))
		children[child] = parent
	}
	testutil.FailErr(t, "list child chats", rows.Err())
	if len(children) == 0 {
		t.Fatal("the released store has no child chat")
	}
	svc := &Service{workers: worker.NewSQLStore(opened)}
	for child, parent := range children {
		var tc tools.ToolContext
		testutil.FailErr(t, "bind workers", svc.bindWorkerSubtree(t.Context(), &parent, &tc))
		if !slices.Contains(slices.Collect(maps.Values(tc.Host.ChildWorkerSessions)), child) {
			t.Errorf("child chat %s is not among %v", child, tc.Host.ChildWorkerSessions)
		}
	}
}

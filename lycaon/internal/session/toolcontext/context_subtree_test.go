package toolcontext

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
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
	sess := &api.Session{ID: "sess-root", ProjectID: "p"}
	if err := svc.recordBinding(sess)(t.Context(), &tc); err != nil {
		t.Fatalf("bind records: %v", err)
	}
	if children, err := svc.ChildWorkerSessions(t.Context(), sess); err != nil || !maps.Equal(children, tc.Host.ChildWorkerSessions) {
		t.Fatalf("workers of the turn = %v, %v; workers of the call = %v", children, err, tc.Host.ChildWorkerSessions)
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

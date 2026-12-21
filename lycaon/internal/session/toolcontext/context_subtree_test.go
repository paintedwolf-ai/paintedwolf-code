package toolcontext

import (
	"context"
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
					{ID: "w-child", ParentSessionID: "sess-root", ChildSessionID: "sess-child"},
				},
				"sess-child": {
					{ID: "w-grandchild", ParentSessionID: "sess-child", ChildSessionID: "sess-grandchild"},
				},
				"sess-unrelated": {
					{ID: "w-other", ParentSessionID: "sess-unrelated", ChildSessionID: "sess-other"},
				},
			},
		},
	}
	var tc tools.ToolContext
	if err := svc.bindWorkerSubtree(t.Context(), &api.Session{ID: "sess-root", ProjectID: "p"}, &tc); err != nil {
		t.Fatalf("bindWorkerSubtree: %v", err)
	}
	if !tc.Host.ChildWorkerIDs["w-child"] || !tc.Host.ChildWorkerIDs["w-grandchild"] || tc.Host.ChildWorkerIDs["w-other"] {
		t.Fatalf("ChildWorkerIDs = %+v", tc.Host.ChildWorkerIDs)
	}
	if !tc.Host.ChildSessionIDs["sess-child"] || !tc.Host.ChildSessionIDs["sess-grandchild"] || tc.Host.ChildSessionIDs["sess-other"] {
		t.Fatalf("ChildSessionIDs = %+v", tc.Host.ChildSessionIDs)
	}

	// Verify producer-bound lineage filters observations accurately: authorized child
	// survives while unrelated session and mismatched session/worker pairs are excluded.
	reach := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:     "sess-root",
			ChildSessions: tc.Host.ChildSessionIDs,
			ChildWorkers:  tc.Host.ChildWorkerIDs,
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
		makeObs("h-child", "sess-child", "w-child"),
		makeObs("h-grandchild", "sess-grandchild", "w-grandchild"),
		makeObs("h-unrelated", "sess-other", "w-other"),
		makeObs("h-foreign-sess-known-worker", "sess-other", "w-child"),
	}
	got := reach.FilterRows(recordrelations.Observations, rows, "")
	if len(got) != 3 || got[0][0] != "h-root" || got[1][0] != "h-child" || got[2][0] != "h-grandchild" {
		t.Fatalf("producer-bound root filtered = %v, want [h-root h-child h-grandchild]", got)
	}
}

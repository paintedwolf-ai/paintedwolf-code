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

func TestBindWorkerSubtreeAndReachForCoordinatingWorker(t *testing.T) {
	svc := &Service{
		workers: stubWorkerLedger{
			byParent: map[string][]api.WorkerTask{
				"sess-root": {
					{ID: "job-a", WorkerRecordID: "w-a", ParentSessionID: "sess-root", ChildSessionID: "sess-a"},
					{ID: "job-b", WorkerRecordID: "w-b", ParentSessionID: "sess-root", ChildSessionID: "sess-b"},
				},
				"sess-a": {
					{ID: "job-v1", WorkerRecordID: "w-v1", ParentSessionID: "sess-a", ChildSessionID: "sess-v1"},
				},
				"sess-b": {
					{ID: "job-v2", WorkerRecordID: "w-v2", ParentSessionID: "sess-b", ChildSessionID: "sess-v2"},
				},
			},
		},
	}

	// Coordinating worker sess-a (IsWorkerChild() == true) binds its own child subtree (w-v1) only.
	var tcA tools.ToolContext
	if err := svc.bindWorkerSubtree(t.Context(), &api.Session{ID: "sess-a", ParentSessionID: "sess-root", ProjectID: "p"}, &tcA); err != nil {
		t.Fatalf("bindWorkerSubtree(sess-a): %v", err)
	}
	if len(tcA.Host.ChildWorkerSessions) != 1 || tcA.Host.ChildWorkerSessions["w-v1"] != "sess-v1" {
		t.Fatalf("sess-a ChildWorkerSessions = %+v, want {w-v1: sess-v1}", tcA.Host.ChildWorkerSessions)
	}

	// Leaf worker sess-v1 has no children.
	var tcV1 tools.ToolContext
	if err := svc.bindWorkerSubtree(t.Context(), &api.Session{ID: "sess-v1", ParentSessionID: "sess-a", ProjectID: "p"}, &tcV1); err != nil {
		t.Fatalf("bindWorkerSubtree(sess-v1): %v", err)
	}
	if len(tcV1.Host.ChildWorkerSessions) != 0 {
		t.Fatalf("leaf sess-v1 ChildWorkerSessions = %+v, want empty", tcV1.Host.ChildWorkerSessions)
	}

	obsMeta, _ := recordrelations.Lookup(string(recordrelations.Observations))
	makeObs := func(h, sid, wid string) []any {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = h
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		return row
	}
	obsRows := [][]any{
		makeObs("h-root", "sess-root", ""),
		makeObs("h-a", "sess-a", "w-a"),
		makeObs("h-v1", "sess-v1", "w-v1"),
		makeObs("h-b", "sess-b", "w-b"),
		makeObs("h-v2", "sess-v2", "w-v2"),
		makeObs("h-swapped", "sess-a", "w-v1"),
	}

	reachA := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-a",
			IsWorker:            true,
			WorkerID:            "w-a",
			ChildWorkerSessions: tcA.Host.ChildWorkerSessions,
		},
	}
	gotA := reachA.FilterRows(recordrelations.Observations, obsRows, "")
	if len(gotA) != 2 || gotA[0][0] != "h-a" || gotA[1][0] != "h-v1" {
		t.Fatalf("coordinating worker sess-a observations = %v, want [h-a h-v1]", gotA)
	}

	reachV1 := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-v1",
			IsWorker:            true,
			WorkerID:            "w-v1",
			ChildWorkerSessions: tcV1.Host.ChildWorkerSessions,
		},
	}
	gotV1 := reachV1.FilterRows(recordrelations.Observations, obsRows, "")
	if len(gotV1) != 1 || gotV1[0][0] != "h-v1" {
		t.Fatalf("leaf worker sess-v1 observations = %v, want [h-v1]", gotV1)
	}
}

package recordaccess

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestTopologyIsolatesWorkers(t *testing.T) {
	// Worker WITHOUT a branch root must still be classified IsWorker=true with
	// authoritative SessionID, WorkerID, LegID, SandboxID, and ReviewAssignments.
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:       "p",
			SessionID:       "sess-w1",
			WorkerJobID:     "job-w1",
			WorkerRecordID:  "worker-w1",
			WorkerLegID:     "leg-w1",
			ParentSessionID: "sess-root",
		},
		Host:   tools.InvocationHost{SandboxID: "sandbox-w1", SessionScratchDir: "/tmp/scratch-not-sandbox", ReviewAssignments: map[string]bool{"rev-1": true}},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: "/tmp/r1"}}},
	}
	top := Topology(tc)
	if !top.IsWorker || top.SessionID != "sess-w1" || top.WorkerID != "worker-w1" || top.LegID != "leg-w1" || top.JobID != "job-w1" || top.SandboxID != "sandbox-w1" || !top.ReviewAssignments["rev-1"] {
		t.Fatalf("worker without branch root topology = %+v", top)
	}
	// A scratch path or branch alone must never fabricate worker, leg, or sandbox identities.
	plainRoot := Topology(tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-plain"},
		Host:     tools.InvocationHost{SessionScratchDir: "/tmp/scratch-only"},
		Source:   tools.InvocationSource{ProjectSourceBranch: "branch-only"},
	})
	if plainRoot.IsWorker || plainRoot.LegID != "" || plainRoot.SandboxID != "" || plainRoot.WorkerID != "" || plainRoot.JobID != "" {
		t.Fatalf("non-authoritative fields fabricated topology = %+v", plainRoot)
	}
	reach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: top}
	obsMeta, _ := recordrelations.Lookup(string(recordrelations.Observations))
	makeObs := func(h, sid, wid, leg string) recordrelations.ReadRow {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = h
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		row[slices.Index(obsMeta.Columns, "leg_id")] = leg
		return recordrelations.ReadRow{Values: row}
	}
	rows := []recordrelations.ReadRow{
		makeObs("h-self", "sess-w1", "worker-w1", "leg-w1"),
		makeObs("h-sibling", "sess-w2", "worker-w2", "leg-w2"),
		makeObs("h-unrelated", "sess-other", "worker-other", "leg-other"),
	}
	if got, _ := reach.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, ""); len(got) != 1 || got[0].Values[0] != "h-self" {
		t.Fatalf("worker isolation filtered = %v, want only h-self", got)
	}
	// Root session binds paired ChildWorkerSessions, excludes swapped siblings
	// within its visible subtree as well as unrelated sessions, and keeps SandboxID empty.
	rootTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-root"},
		Host: tools.InvocationHost{
			ChildWorkerSessions: map[string]string{
				"worker-w1": "sess-w1",
				"worker-w2": "sess-w2",
			},
		},
	}
	rootTop := Topology(rootTC)
	if rootTop.SandboxID != "" {
		t.Fatalf("local root SandboxID = %q, want empty", rootTop.SandboxID)
	}
	rootReach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: rootTop}
	swappedRows := append(slices.Clone(rows), makeObs("h-swapped", "sess-w1", "worker-w2", "leg-w1"))
	if got, _ := rootReach.FilterReadRows(recordrelations.Observations, swappedRows, recordrelations.Request{}, ""); len(got) != 2 || got[0].Values[0] != "h-self" || got[1].Values[0] != "h-sibling" {
		t.Fatalf("root lineage filtered = %v, want [h-self h-sibling] (swapped sibling and unrelated excluded)", got)
	}
}

package invariants_test

import (
	"context"

	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestRecordWritePolicyAndReleasedDenials(t *testing.T) {
	bundled, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load profiles", err)
	i := slices.IndexFunc(bundled, func(p sandbox.ToolProfile) bool { return p.ID == "coordinator" })
	if i < 0 {
		t.Fatal("missing coordinator")
	}
	p := bundled[i]
	p.DenyTools = []string{"task"}
	p.DenyRecordWriteOperations, err = sandbox.TranslateReleasedSelectors(p.DenyTools, nil, nil, nil)
	contractcheck.FailErr(t, "translate denials", err)
	p.RecordWriteOperations = append(slices.Clone(p.RecordWriteOperations), "workers.insert")
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{p})
	reach, ok := boundary.ProfileRecordsReach(context.Background(), "session", p.ID, recordrelations.Topology{SessionID: "session"})
	if !ok || reach.WriteOperations["workers.insert"] || !reach.WriteOperations["workers.results_ahead"] || !reach.WriteOperations["workers.stop"] {
		t.Fatalf("profile writes after task denial: %v", reach.WriteOperations)
	}
}

package invariants_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestRecordWritePolicyAndOverlays verifies profile write kinds, frozen/live
// intersection, released v1.0.2 overlay translation, explicit empty grants,
// and approval-rule denial during a running round.
func TestRecordWritePolicyAndOverlays(t *testing.T) {
	t.Parallel()

	bundled, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)

	ovRaw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t),
		"lycaon", "internal", "sandbox", "testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	contractcheck.FailErr(t, "read v1.0.2 overlay fixture", err)
	ov, err := sandbox.ParseRecordsOverlay(ovRaw)
	contractcheck.FailErr(t, "ParseRecordsOverlay", err)

	narrowed, err := sandbox.NarrowProfileRecords(bundled[0], ov)
	contractcheck.FailErr(t, "NarrowProfileRecords", err)

	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{narrowed})
	reach, ok := boundary.RecordsReach(context.Background(), "s1", narrowed.ID, nil, nil, recordrelations.Topology{
		SessionID: "s1",
		WorkerID:  "w1",
		LegID:     "leg-1",
		IsWorker:  true,
	})
	if !ok {
		t.Fatal("RecordsReach returned !ok")
	}
	if reach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatal("v1.0.2 overlay denying delegate_dispatch must narrow coordination writes")
	}
	if !reach.AllowedWriteKind(recordrelations.SessionKind) {
		t.Fatal("v1.0.2 overlay denying delegate_dispatch + read-only delegate_status must keep session writes")
	}

	// Approval-rule denial on coordination during a running round populates DeniedKinds.
	fullBoundary := sandbox.NewBoundary(sandbox.Config{}, bundled)
	deniedReach, ok := fullBoundary.RecordsReach(
		context.Background(),
		"s1",
		bundled[0].ID,
		map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
		nil,
		recordrelations.Topology{SessionID: "s1", WorkerID: "w1", LegID: "leg-1", IsWorker: true},
	)
	if !ok {
		t.Fatal("RecordsReach returned !ok for denied coordination")
	}
	if !deniedReach.DeniedKinds[recordrelations.CoordinationKind] || deniedReach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatalf("denied coordination rule did not record DeniedKinds / remove write kind: %+v", deniedReach)
	}
}

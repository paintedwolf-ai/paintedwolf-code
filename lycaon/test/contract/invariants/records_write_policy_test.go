package invariants_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// TestRecordWritePolicyAndOverlays verifies explicit shipped profile write
// grants, catalog-joined released v1.0.2 handoff_* and retired-tool selector
// translation, and in-flight worker preservation under a coordination deny rule.
func TestRecordWritePolicyAndOverlays(t *testing.T) {
	t.Parallel()

	bundled, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)

	byID := map[string]sandbox.ToolProfile{}
	for _, p := range bundled {
		byID[p.ID] = p
	}
	implProf, ok := byID["implement"]
	if !ok {
		t.Fatal("missing shipped implement profile")
	}

	fullBoundary := sandbox.NewBoundary(sandbox.Config{}, bundled)
	workerTopo := recordrelations.Topology{SessionID: "s1", WorkerID: "w1", LegID: "leg-1", IsWorker: true}

	// Catalog-joined v1.0.2 overlay: handoff_* and delegate_dispatch remove their
	// catalog-declared operations while retaining deliveries.insert and shared_findings.insert.
	catalog := append(slices.Clone(recordrelations.All()),
		recordrelations.Relation{
			Name: "path_reservations",
			Kind: recordrelations.CoordinationKind,
			Write: &recordrelations.WriteSpec{
				Operations: []recordrelations.WriteOperation{
					{ID: "path_reservations.reserve", ReleasedTools: []string{"handoff_reserve"}},
					{ID: "path_reservations.release", ReleasedTools: []string{"handoff_release", "handoff_release_all"}},
				},
			},
		},
		recordrelations.Relation{
			Name: "deliveries",
			Kind: recordrelations.CoordinationKind,
			Write: &recordrelations.WriteSpec{
				Operations: []recordrelations.WriteOperation{
					{ID: "deliveries.insert", ReleasedTools: []string{"complete_leg"}},
				},
			},
		},
		recordrelations.Relation{
			Name: "workers",
			Kind: recordrelations.CoordinationKind,
			Write: &recordrelations.WriteSpec{
				Operations: []recordrelations.WriteOperation{
					{ID: "workers.insert", ReleasedTools: []string{"delegate_dispatch"}},
				},
			},
		},
	)

	ovRaw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t),
		"lycaon", "internal", "sandbox", "testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	contractcheck.FailErr(t, "read v1.0.2 overlay fixture", err)
	ov, err := sandbox.ParseRecordsOverlay(ovRaw)
	contractcheck.FailErr(t, "ParseRecordsOverlay", err)

	narrowed, err := sandbox.NarrowProfileRecordsWithCatalog(implProf, ov, nil, catalog, toolcontract.Retired)
	contractcheck.FailErr(t, "NarrowProfileRecordsWithCatalog", err)

	ovBoundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{narrowed})
	reach, ok := ovBoundary.RecordsReach(context.Background(), "s1", narrowed.ID, nil, nil, workerTopo)
	if !ok {
		t.Fatal("RecordsReach returned !ok for narrowed implement")
	}
	if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.reserve") ||
		reach.AllowedWriteOperation(recordrelations.CoordinationKind, "workers.insert") {
		t.Fatal("v1.0.2 overlay must remove path_reservations.reserve and workers.insert")
	}
	if !reach.AllowedWriteOperation(recordrelations.CoordinationKind, "deliveries.insert") ||
		!reach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
		t.Fatal("v1.0.2 overlay must retain deliveries.insert and shared_findings.insert")
	}

	// Approval-rule denial on coordination preserves an in-flight worker's
	// authorized coordination writes while barring coordinator new rounds.
	deniedWorkerReach, ok := fullBoundary.RecordsReach(
		context.Background(),
		"s1",
		implProf.ID,
		map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
		nil,
		workerTopo,
	)
	if !ok {
		t.Fatal("RecordsReach returned !ok for denied coordination worker")
	}
	if !deniedWorkerReach.DeniedKinds[recordrelations.CoordinationKind] || !deniedWorkerReach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatalf("in-flight worker should retain coordination write kind: %+v", deniedWorkerReach)
	}

	coordTopo := recordrelations.Topology{SessionID: "s-coord", ChildWorkerSessions: map[string]string{"w1": "s1"}}
	deniedCoordReach, ok := fullBoundary.RecordsReach(
		context.Background(),
		"s-coord",
		"coordinator",
		map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true},
		nil,
		coordTopo,
	)
	if !ok {
		t.Fatal("RecordsReach returned !ok for denied coordination coordinator")
	}
	if !deniedCoordReach.DeniedKinds[recordrelations.CoordinationKind] || !deniedCoordReach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatalf("a coordinator with workers must keep their records under a coordination deny: %+v", deniedCoordReach)
	}
}

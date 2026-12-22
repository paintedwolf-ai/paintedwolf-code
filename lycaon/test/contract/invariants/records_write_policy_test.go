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

// TestRecordWritePolicyAndOverlays verifies explicit shipped profile write
// grants, released v1.0.2 handoff_* and retired-tool selector translation,
// shipped profile parity (implement vs explore_readonly), and in-flight worker
// preservation under a coordination deny rule.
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
	exploreProf, ok := byID["explore_readonly"]
	if !ok {
		t.Fatal("missing shipped explore_readonly profile")
	}

	// Shipped profile parity: implement allows path_reservations.*, while
	// explore_readonly (which denies handoff_*) withholds path_reservations.*
	// while retaining deliveries.insert and shared_findings.insert.
	fullBoundary := sandbox.NewBoundary(sandbox.Config{}, bundled)
	workerTopo := recordrelations.Topology{SessionID: "s1", WorkerID: "w1", LegID: "leg-1", IsWorker: true}

	implReach, ok := fullBoundary.RecordsReach(context.Background(), "s1", implProf.ID, nil, nil, workerTopo)
	if !ok {
		t.Fatal("RecordsReach returned !ok for implement")
	}
	if !implReach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.reserve") {
		t.Fatal("implement profile must retain path_reservations.reserve")
	}

	exploreReach, ok := fullBoundary.RecordsReach(context.Background(), "s1", exploreProf.ID, nil, nil, workerTopo)
	if !ok {
		t.Fatal("RecordsReach returned !ok for explore_readonly")
	}
	if exploreReach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.reserve") ||
		exploreReach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.release") {
		t.Fatal("explore_readonly profile must deny path_reservations.* (handoff_* parity)")
	}
	if !exploreReach.AllowedWriteOperation(recordrelations.CoordinationKind, "deliveries.insert") ||
		!exploreReach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
		t.Fatal("explore_readonly profile must retain deliveries.insert and shared_findings.insert")
	}

	// Apply v1.0.2 overlay (denying handoff_* and delegate_dispatch) to implement:
	// removes path_reservations.* and workers.start while keeping deliveries and findings.
	ovRaw, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t),
		"lycaon", "internal", "sandbox", "testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	contractcheck.FailErr(t, "read v1.0.2 overlay fixture", err)
	ov, err := sandbox.ParseRecordsOverlay(ovRaw)
	contractcheck.FailErr(t, "ParseRecordsOverlay", err)

	narrowed, err := sandbox.NarrowProfileRecords(implProf, ov)
	contractcheck.FailErr(t, "NarrowProfileRecords", err)

	ovBoundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{narrowed})
	reach, ok := ovBoundary.RecordsReach(context.Background(), "s1", narrowed.ID, nil, nil, workerTopo)
	if !ok {
		t.Fatal("RecordsReach returned !ok for narrowed implement")
	}
	if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.reserve") ||
		reach.AllowedWriteOperation(recordrelations.CoordinationKind, "workers.start") {
		t.Fatal("v1.0.2 overlay must remove path_reservations.reserve and workers.start")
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
		t.Fatalf("in-flight worker should retain coordination write kind under Decision 276: %+v", deniedWorkerReach)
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
	if !deniedCoordReach.DeniedKinds[recordrelations.CoordinationKind] || deniedCoordReach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatalf("coordinator under coordination deny must lose coordination write kind: %+v", deniedCoordReach)
	}
}

package records_test

import (
	"path/filepath"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestDurablePassLifecycleAndWorkflowGateProofs exercises the real
// FullPassStore persistence of frozen required roots, incarnations, and start
// order across reopen/restart, and verifies project-wide proofs of a stored
// pass.
func TestDurablePassLifecycleAndWorkflowGateProofs(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "passes.db")
	store := testdbfixture.OpenPath(t, dbPath)
	scanStore := scanbase.NewSQLStore(store)

	t0 := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	reqRoots := []scanbase.RequiredRoot{
		{ProjectID: "proj-a", RootID: "root-a", Incarnation: "inc-a1", Scanners: []string{"opengrep"}},
		{ProjectID: "proj-a", RootID: "root-b", Incarnation: "inc-b1", Scanners: []string{"opengrep"}},
	}

	// Pass P1: created with two frozen required roots, both complete.
	testutil.FailErr(t, "insert P1", scanStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-1", CanonicalPath: "/repo/a", Scanners: []string{"opengrep"}, Trigger: api.ScanTriggerManual,
		RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "proof P1 root-a", scanStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-1", RootID: "root-a", Incarnation: "inc-a1", Complete: true, ProofDigest: "d-a1",
	}))
	testutil.FailErr(t, "proof P1 root-b", scanStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-1", RootID: "root-b", Incarnation: "inc-b1", Complete: true, ProofDigest: "d-b1",
	}))

	// Pass P2: newer pass where root-a completes and root-b is missing/failed.
	testutil.FailErr(t, "insert P2", scanStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-2", CanonicalPath: "/repo/a", Scanners: []string{"opengrep"}, Trigger: api.ScanTriggerManual,
		RequestedAt: t0.Add(time.Minute), RequiredRoots: reqRoots, StartOrder: 2,
	}))
	testutil.FailErr(t, "proof P2 root-a", scanStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-2", RootID: "root-a", Incarnation: "inc-a1", Complete: true, ProofDigest: "d-a2",
	}))

	// Reopen DB to prove frozen required roots and start order survive restart.
	testutil.FailErr(t, "close db", store.Close())
	reopened := testdbfixture.OpenPath(t, dbPath)
	scanStore = scanbase.NewSQLStore(reopened)

	// Query through real FullPassStore -> scan_current_assessment() must stay P1,
	// scan_latest_attempt() must be P2, and P2 must preserve both frozen required roots.
	view, err := scanStore.FullPasses.OpenReadView(ctx)
	testutil.FailErr(t, "open read view", err)
	defer view.Close()
	passes, err := view.PassesForScope(ctx, "proj-a", "root-a", "inc-a1", "/repo/a")
	testutil.FailErr(t, "list passes for root-a", err)
	if len(passes) != 2 || passes[0].Pass.PassID != "pass-2" || passes[0].Pass.Complete || len(passes[0].Pass.RequiredRoots) != 2 {
		t.Fatalf("unexpected P2 after restart: %+v", passes)
	}
	if passes[1].Pass.PassID != "pass-1" || !passes[1].Pass.Complete || len(passes[1].Pass.RequiredRoots) != 2 {
		t.Fatalf("unexpected P1 after restart: %+v", passes)
	}

	// Verify the project-wide gate against the stored passes.
	resA := scanbase.ComputeResultDigest("scan_totals_for_pass", "s1|opengrep|complete|high|1")
	resB := scanbase.ComputeResultDigest("scan_totals_for_pass", "s2|opengrep|complete|low|0")
	mint := func(rootID, inc, op, resDigest string, complete, withheld, subtotal bool) scanbase.PassProof {
		p := scanbase.PassProof{
			Operation:         op,
			ResultDigest:      resDigest,
			Audience:          "coordinator",
			PassID:            "pass-1",
			RootID:            rootID,
			RootIncarnation:   inc,
			BaselineScanID:    "scan-base",
			InventoryRevision: "rev-1",
			ScopeComplete:     complete,
			Withheld:          withheld,
			IsSubtotal:        subtotal,
		}
		p.Digest = scanbase.ComputeProofDigest(p)
		return p
	}
	proofA := mint("root-a", "inc-a1", "scan_totals_for_pass", resA, true, false, false)
	proofB := mint("root-b", "inc-b1", "scan_totals_for_pass", resB, true, false, false)
	expect := scanbase.GateExpectation{
		Operation:           "scan_totals_for_pass",
		Audience:            "coordinator",
		BaselineScanID:      "scan-base",
		InventoryRevision:   "rev-1",
		ExpectedRootResults: map[string]string{"root-a": resA, "root-b": resB},
	}

	// Valid two-root pass satisfies the real workflow obligation gate.
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, proofB}, expect); err != nil {
		t.Fatalf("valid two-root pass rejected by workflow gate: %v", err)
	}

	// Failing controls:
	// 1. Missing root proof.
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA}, expect); err == nil {
		t.Fatal("control failed: gate accepted with root-b proof missing")
	}
	// 2. Duplicate root proof (two copies of root-a).
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, proofA}, expect); err == nil {
		t.Fatal("control failed: gate accepted duplicate root proof")
	}
	// 3. Substituted result digest on root-b.
	subB := mint("root-b", "inc-b1", "scan_totals_for_pass", scanbase.ComputeResultDigest("scan_totals_for_pass", "forged"), true, false, false)
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, subB}, expect); err == nil {
		t.Fatal("control failed: gate accepted substituted host result")
	}
	// 4. Withheld or partial proof.
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, mint("root-b", "inc-b1", "scan_totals_for_pass", resB, true, true, true)}, expect); err == nil {
		t.Fatal("control failed: gate accepted withheld proof")
	}
	// 5. Rewound root incarnation.
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, mint("root-b", "inc-b2", "scan_totals_for_pass", resB, true, false, false)}, expect); err == nil {
		t.Fatal("control failed: gate accepted proof after root incarnation rewind")
	}
	// 6. Incomplete pass P2 cannot satisfy gate even with proofs.
	if err := scanbase.VerifyProjectWideGate(passes[0].Pass, []scanbase.PassProof{proofA, proofB}, expect); err == nil {
		t.Fatal("control failed: gate accepted incomplete pass P2")
	}
	// 7. Missing ExpectedRootResults entry for a frozen required root is rejected.
	missingExpect := expect
	missingExpect.ExpectedRootResults = map[string]string{"root-a": resA}
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, proofB}, missingExpect); err == nil {
		t.Fatal("control failed: gate accepted absent ExpectedRootResults entry for root-b")
	}
	// 8. Missing expected operation or inventory revision is rejected.
	noOp := expect
	noOp.Operation = ""
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, proofB}, noOp); err == nil {
		t.Fatal("control failed: gate accepted empty expected Operation")
	}
	noRev := expect
	noRev.InventoryRevision = ""
	if err := scanbase.VerifyProjectWideGate(passes[1].Pass, []scanbase.PassProof{proofA, proofB}, noRev); err == nil {
		t.Fatal("control failed: gate accepted empty expected InventoryRevision")
	}
}

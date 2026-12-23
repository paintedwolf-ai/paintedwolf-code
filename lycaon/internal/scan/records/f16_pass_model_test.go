package records_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestF16DurablePassLifecycleAndWorkflowGateProofs exercises the real
// FullPassStore persistence of frozen required roots, incarnations, and start
// order across reopen/restart, and verifies project-wide proofs through the
// real WorkflowObligation.VerifyPassProofs gate.
func TestF16DurablePassLifecycleAndWorkflowGateProofs(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "passes.db")
	store, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)
	scanStore := scanbase.NewSQLStore(store)

	t0 := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	reqRoots := []scanbase.RequiredRoot{
		{RootID: "root-a", Incarnation: "inc-a1"},
		{RootID: "root-b", Incarnation: "inc-b1"},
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
	reopened, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db", err)
	t.Cleanup(func() { _ = reopened.Close() })
	scanStore = scanbase.NewSQLStore(reopened)

	// Query through real FullPassStore -> scan_current_assessment() must stay P1,
	// scan_latest_attempt() must be P2, and P2 must preserve both frozen required roots.
	passes, err := scanStore.FullPasses.ListPassesForRoot(ctx, "root-a")
	testutil.FailErr(t, "list passes for root-a", err)
	if len(passes) != 2 || passes[0].PassID != "pass-2" || passes[0].Complete || len(passes[0].RequiredRoots) != 2 {
		t.Fatalf("unexpected P2 after restart: %+v", passes)
	}
	if passes[1].PassID != "pass-1" || !passes[1].Complete || len(passes[1].RequiredRoots) != 2 {
		t.Fatalf("unexpected P1 after restart: %+v", passes)
	}

	// Verify project-wide gate through the real WorkflowObligation.VerifyPassProofs.
	obligation := &scanbase.WorkflowObligation{Passes: scanStore.FullPasses}
	resA := scanrecords.ComputeResultDigest("scan_totals_for_pass", "s1|opengrep|complete|high|1")
	resB := scanrecords.ComputeResultDigest("scan_totals_for_pass", "s2|opengrep|complete|low|0")
	mint := func(rootID, inc, op, resDigest string, complete, withheld, subtotal bool) scanrecords.Proof {
		p := scanrecords.Proof{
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
		p.Digest = scanrecords.ComputeProofDigest(p)
		return p
	}
	proofA := mint("root-a", "inc-a1", "scan_totals_for_pass", resA, true, false, false)
	proofB := mint("root-b", "inc-b1", "scan_totals_for_pass", resB, true, false, false)
	expect := scanrecords.GateExpectation{
		Operation:           "scan_totals_for_pass",
		Audience:            "coordinator",
		BaselineScanID:      "scan-base",
		InventoryRevision:   "rev-1",
		ExpectedRootResults: map[string]string{"root-a": resA, "root-b": resB},
	}

	// Valid two-root pass satisfies the real workflow obligation gate.
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, proofB}, expect); err != nil {
		t.Fatalf("valid two-root pass rejected by workflow gate: %v", err)
	}

	// Failing controls:
	// 1. Missing root proof.
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA}, expect); err == nil {
		t.Fatal("control failed: gate accepted with root-b proof missing")
	}
	// 2. Duplicate root proof (two copies of root-a).
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, proofA}, expect); err == nil {
		t.Fatal("control failed: gate accepted duplicate root proof")
	}
	// 3. Substituted result digest on root-b.
	subB := mint("root-b", "inc-b1", "scan_totals_for_pass", scanrecords.ComputeResultDigest("scan_totals_for_pass", "forged"), true, false, false)
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, subB}, expect); err == nil {
		t.Fatal("control failed: gate accepted substituted host result")
	}
	// 4. Withheld or partial proof.
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, mint("root-b", "inc-b1", "scan_totals_for_pass", resB, true, true, true)}, expect); err == nil {
		t.Fatal("control failed: gate accepted withheld proof")
	}
	// 5. Rewound root incarnation.
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, mint("root-b", "inc-b2", "scan_totals_for_pass", resB, true, false, false)}, expect); err == nil {
		t.Fatal("control failed: gate accepted proof after root incarnation rewind")
	}
	// 6. Incomplete pass P2 cannot satisfy gate even with proofs.
	if err := obligation.VerifyPassProofs(ctx, "pass-2", []scanrecords.Proof{proofA, proofB}, expect); err == nil {
		t.Fatal("control failed: gate accepted incomplete pass P2")
	}
	// 7. Missing ExpectedRootResults entry for a frozen required root is rejected.
	missingExpect := expect
	missingExpect.ExpectedRootResults = map[string]string{"root-a": resA}
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, proofB}, missingExpect); err == nil {
		t.Fatal("control failed: gate accepted absent ExpectedRootResults entry for root-b")
	}
	// 8. Missing expected operation or inventory revision is rejected.
	noOp := expect
	noOp.Operation = ""
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, proofB}, noOp); err == nil {
		t.Fatal("control failed: gate accepted empty expected Operation")
	}
	noRev := expect
	noRev.InventoryRevision = ""
	if err := obligation.VerifyPassProofs(ctx, "pass-1", []scanrecords.Proof{proofA, proofB}, noRev); err == nil {
		t.Fatal("control failed: gate accepted empty expected InventoryRevision")
	}
}

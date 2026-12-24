package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestCadenceMultiRootOverlappingProjectsAndProofRecovery exercises the real
// production cadence -> SQLite -> WorkflowObligation flow across:
//   - two roots under one project-wide pass,
//   - overlapping projects sharing a canonical path (no cross-project reuse or claims),
//   - multiple recipients with distinct root visibility on the same pass,
//   - reordered settlements across roots,
//   - transient proof persistence failure on OnTerminal + durable recovery across reopen.
func TestCadenceMultiRootOverlappingProjectsAndProofRecovery(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "multiroot-gate.db")
	rawDB := testdbfixture.OpenPath(t, dbPath)

	// Seed two overlapping projects and three workflow runs / recipients.
	testdbseed.InsertWorkflowRun(t, rawDB, "wf-p1-a", "sess-a", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, rawDB, "wf-p1-b", "sess-b", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, rawDB, "wf-p2", "sess-p2", testdbseed.DefaultProjectID)

	dirShared := t.TempDir()
	dirApp := t.TempDir()
	seedNonEmptyProject(t, dirShared)
	seedNonEmptyProject(t, dirApp)
	cpShared, err := scanbase.CanonicalPath(dirShared)
	testutil.FailErr(t, "canonical shared", err)
	cpApp, err := scanbase.CanonicalPath(dirApp)
	testutil.FailErr(t, "canonical app", err)

	wireProjectRoots := func(s *Service) {
		s.RootIdentity = func(_ context.Context, projectID, cp string) (scanbase.RequiredRoot, bool, error) {
			switch projectID {
			case "proj-1":
				if cp == cpShared {
					return scanbase.RequiredRoot{RootID: "root-p1-shared", Incarnation: "p1-v1"}, true, nil
				}
				if cp == cpApp {
					return scanbase.RequiredRoot{RootID: "root-p1-app", Incarnation: "p1-v1"}, true, nil
				}
			case "proj-2":
				if cp == cpShared {
					return scanbase.RequiredRoot{RootID: "root-p2-shared", Incarnation: "p2-v1"}, true, nil
				}
			}
			// Ambiguous canonical path with no projectID must fail closed.
			if projectID == "" && cp == cpApp {
				return scanbase.RequiredRoot{RootID: "root-p1-app", Incarnation: "p1-v1"}, true, nil
			}
			return scanbase.RequiredRoot{}, false, nil
		}
		// sess-a can read both proj-1 roots; sess-b is withheld on root-p1-app;
		// sess-p2 can only read proj-2's root-p2-shared.
		s.RootVisible = func(_ context.Context, sessionID, rootID string) (bool, error) {
			switch sessionID {
			case "sess-a":
				return rootID == "root-p1-shared" || rootID == "root-p1-app", nil
			case "sess-b":
				return rootID == "root-p1-shared", nil
			case "sess-p2":
				return rootID == "root-p2-shared", nil
			default:
				return false, nil
			}
		}
	}

	clock := newTestClock()
	svc, store := newTestCadenceOn(t, clock, rawDB)
	wireProjectRoots(svc)

	testutil.FailErr(t, "BaselineRoot shared", svc.BaselineRoot(ctx, dirShared))
	testutil.FailErr(t, "BaselineRoot app", svc.BaselineRoot(ctx, dirApp))

	// 1. Project 1 starts a two-root project-wide pass for recipient sess-a.
	passP1, err := svc.RequestFull(ctx, dirShared, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID:       "wf-p1-a",
		SessionID:           "sess-a",
		ProjectID:           "proj-1",
		AdditionalRootPaths: []string{dirApp},
	})
	testutil.FailErr(t, "RequestFull proj-1 sess-a", err)

	p1Roots, hasFrozen, err := store.FullPasses.RequiredRootsForPass(ctx, passP1.ID)
	testutil.FailErr(t, "RequiredRootsForPass proj-1", err)
	if !hasFrozen || len(p1Roots) != 2 {
		t.Fatalf("proj-1 frozen roots = %+v (hasFrozen=%v), want 2 roots", p1Roots, hasFrozen)
	}

	// 2. Recipient sess-b requests the SAME compatible two-root proj-1 pass and
	//    reuses passP1.
	passP1B, err := svc.RequestFull(ctx, dirShared, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID:       "wf-p1-b",
		SessionID:           "sess-b",
		ProjectID:           "proj-1",
		AdditionalRootPaths: []string{dirApp},
	})
	testutil.FailErr(t, "RequestFull proj-1 sess-b", err)
	if passP1B.ID != passP1.ID {
		t.Fatalf("compatible recipient sess-b created %s instead of joining %s", passP1B.ID, passP1.ID)
	}

	// 3. Overlapping project 2 requests a single-root pass on the SAME canonical
	//    path dirShared. It must NOT reuse proj-1's open pass.
	passP2, err := svc.RequestFull(ctx, dirShared, []string{"lycaon-sast"}, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID: "wf-p2",
		SessionID:     "sess-p2",
		ProjectID:     "proj-2",
	})
	testutil.FailErr(t, "RequestFull proj-2", err)
	if passP2.ID == passP1.ID {
		t.Fatalf("overlapping proj-2 reused incompatible proj-1 pass %s", passP1.ID)
	}
	p2Roots, _, err := store.FullPasses.RequiredRootsForPass(ctx, passP2.ID)
	testutil.FailErr(t, "RequiredRootsForPass proj-2", err)
	if len(p2Roots) != 1 || p2Roots[0].RootID != "root-p2-shared" {
		t.Fatalf("proj-2 frozen roots = %+v, want [root-p2-shared]", p2Roots)
	}

	// Verify proj-1's pass linked actual scans for BOTH dirShared and dirApp.
	p1Scans, err := store.FullPasses.PassScans(ctx, passP1.ID)
	testutil.FailErr(t, "PassScans proj-1", err)
	if len(p1Scans) != 2 {
		t.Fatalf("proj-1 pass scans = %d, want 2 (one per required root)", len(p1Scans))
	}

	// 4. Reordered settlement + transient proof persistence failure:
	//    Claim both proj-1 scans, settle dirApp FIRST while injecting a transient
	//    proof-write failure, then clear the hook and settle dirShared.
	var appScan, sharedScan *api.CodeScan
	for i := 0; i < 2; i++ {
		claimed, cErr := store.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "ClaimNext", cErr)
		if claimed.AssessmentID != passP1.ID {
			t.Fatalf("unexpected claimed scan assessment %q", claimed.AssessmentID)
		}
		if claimed.CanonicalPath == cpApp {
			appScan = claimed
		} else {
			sharedScan = claimed
		}
	}
	if appScan == nil || sharedScan == nil {
		t.Fatalf("expected scans for both roots, got app=%v shared=%v", appScan, sharedScan)
	}

	makeFinding := func(fp, ruleID, path string, line int) *scanoutput.Result {
		findings := []api.SecurityFinding{{
			RuleID:  ruleID,
			Level:   api.FindingLevelHigh,
			Message: "nonempty finding for " + path,
			Tool:    api.ToolDescriptor{DriverID: "lycaon-sast"},
			Fingerprints: api.SecurityFindingFingerprints{
				Primary: fp,
			},
			Locations: []api.SecurityFindingLocation{{URI: path, StartLine: line}},
		}}
		return &scanoutput.Result{FindingsCount: len(findings), Findings: findings}
	}

	// Inject transient failure on OnTerminal for dirApp.
	svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
		if proof.RootID == "root-p1-app" {
			return errors.New("transient sqlite busy")
		}
		return nil
	}
	won, err := store.Runs.MarkComplete(ctx, appScan, makeFinding("fp-app-1", "sast.app", "main.go", 10))
	testutil.FailErr(t, "MarkComplete app", err)
	if !won {
		t.Fatal("MarkComplete app lost")
	}
	appDone, err := store.Reads.Get(ctx, appScan.ID)
	testutil.FailErr(t, "Get appDone", err)
	svc.OnTerminal(ctx, *appDone)

	// Clear transient failure and settle dirShared second (reordered settlement).
	svc.ProofPersistHook = nil
	won, err = store.Runs.MarkComplete(ctx, sharedScan, makeFinding("fp-shared-1", "sast.shared", "main.go", 20))
	testutil.FailErr(t, "MarkComplete shared", err)
	if !won {
		t.Fatal("MarkComplete shared lost")
	}
	sharedDone, err := store.Reads.Get(ctx, sharedScan.ID)
	testutil.FailErr(t, "Get sharedDone", err)
	svc.OnTerminal(ctx, *sharedDone)

	// 5. Reopen DB from disk (simulating restart after the transient proof write
	//    failure on root-p1-app).
	testutil.FailErr(t, "close db", rawDB.Close())
	reopened := testdbfixture.OpenPath(t, dbPath)
	reopenedSvc, reopenedStore := newTestCadenceOn(t, clock, reopened)
	wireProjectRoots(reopenedSvc)

	makeObligation := func(sessionID string, withReconcile bool) *scanbase.WorkflowObligation {
		ob := &scanbase.WorkflowObligation{
			Reads:  reopenedStore.Reads,
			Passes: reopenedStore.FullPasses,
			Params: func(_ context.Context, _, _, _ string) (map[string]any, error) {
				return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
			},
			Runs: func(_ context.Context, runID string) (*api.WorkflowRun, error) {
				return &api.WorkflowRun{ID: runID, SessionID: sessionID}, nil
			},
		}
		if withReconcile {
			ob.ReconcileProofs = reopenedSvc.ReconcilePassRootProofs
		}
		return ob
	}

	// Before durable reconciliation, root-p1-app's proof is missing due to the
	// transient write failure -> gate must fail closed (never infer success).
	beforeRec, err := makeObligation("sess-a", false).Status(ctx, "wf-p1-a", "verify")
	testutil.FailErr(t, "Status before recovery", err)
	if beforeRec.Status != api.ObligationStatusFailed {
		t.Fatalf("status before proof recovery = %q (err=%q), want failed", beforeRec.Status, beforeRec.Error)
	}

	// With durable reconciliation enabled:
	// (a) sess-a (authorized for BOTH roots) recovers root-p1-app's proof and SUCCEEDS.
	afterRecA, err := makeObligation("sess-a", true).Status(ctx, "wf-p1-a", "verify")
	testutil.FailErr(t, "Status sess-a after recovery", err)
	if afterRecA.Status != api.ObligationStatusComplete {
		t.Fatalf("sess-a status after recovery = %q (err=%q), want complete", afterRecA.Status, afterRecA.Error)
	}

	// (b) sess-b (withheld on root-p1-app) STILL FAILS with withheld_scope even
	//     though sess-a's complete proofs exist in the same pass!
	afterRecB, err := makeObligation("sess-b", true).Status(ctx, "wf-p1-b", "verify")
	testutil.FailErr(t, "Status sess-b after recovery", err)
	if afterRecB.Status != api.ObligationStatusFailed || !strings.Contains(afterRecB.Error, "withheld_scope") {
		t.Fatalf("sess-b status = %q (err=%q), want failed withheld_scope", afterRecB.Status, afterRecB.Error)
	}

	// (c) Verify SQL scan_totals_for_pass proof_digest equals the durable
	//     PassRootProof.ProofDigest for sess-a on root-p1-app with nonempty findings.
	recProv := &scanrecords.Provider{
		Coordinator: reopenedSvc.Coordinator,
		Passes:      reopenedStore.FullPasses,
	}
	appReaders := &recordrelations.Readers{}
	recProv.BindRoot(appReaders, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-1",
		RootID:          "root-p1-app",
		RootIncarnation: "p1-v1",
		CanonicalPath:   cpApp,
		Audience:        scanbase.SessionProofAudience("sess-a"),
	}, "sess-a")
	sqlTotals, _, err := appReaders.ScanTotalsForPass(ctx, recordrelations.Request{
		Equal: map[string]any{"pass_id": passP1.ID},
	})
	testutil.FailErr(t, "ScanTotalsForPass", err)
	if len(sqlTotals) == 0 {
		t.Fatal("ScanTotalsForPass returned no rows for root-p1-app")
	}
	storedP1Proofs, err := reopenedStore.FullPasses.ListPassRootProofs(ctx, passP1.ID)
	testutil.FailErr(t, "ListPassRootProofs passP1", err)
	var durableAppDigest string
	for _, pr := range storedP1Proofs {
		if pr.RootID == "root-p1-app" && pr.Audience == scanbase.SessionProofAudience("sess-a") {
			durableAppDigest = pr.ProofDigest
			break
		}
	}
	if durableAppDigest == "" || sqlTotals[0].ProofDigest != durableAppDigest {
		t.Fatalf("SQL proof_digest %q != durable ProofDigest %q", sqlTotals[0].ProofDigest, durableAppDigest)
	}

	// (d) Authoritative membership & dispatch-time snapshot binding controls:
	//     1. Foreign series pointing at passP1 must be rejected by both
	//        BindPassRootSnapshot and ensureAssessmentForScan.
	dirThird := t.TempDir()
	seedNonEmptyProject(t, dirThird)
	cpThird, err := scanbase.CanonicalPath(dirThird)
	testutil.FailErr(t, "canonical third", err)
	testutil.FailErr(t, "seed foreign series", reopenedStore.Series.UpsertSeries(ctx, scanbase.SeriesRow{
		CanonicalPath:  cpThird,
		ScannerID:      "lycaon-sast",
		Categories:     []api.ScanCategory{api.ScanCategorySAST},
		DesiredPassID:  passP1.ID,
		DispatchPassID: passP1.ID,
	}))
	if err := reopenedStore.FullPasses.BindPassRootSnapshot(ctx, passP1.ID, cpThird, "snap-third-foreign"); err == nil {
		t.Fatal("BindPassRootSnapshot accepted a foreign series not in frozen pass membership")
	}
	if err := reopenedStore.Runs.Insert(ctx, api.CodeScan{
		CanonicalPath:    cpThird,
		ScannerID:        "lycaon-sast",
		AssessmentID:     passP1.ID,
		SourceSnapshotID: "snap-third-foreign",
		TargetKind:       api.ScanTargetFull,
		Status:           api.CodeScanStatusPending,
	}, nil, ""); err == nil {
		t.Fatal("ensureAssessmentForScan accepted a foreign series into multi-root pass")
	}
	//     2. Stale first secondary result: on a fresh two-root pass with NO prior
	//        secondary scan, dispatch binds snap-app-live; a stale first result
	//        (snap-app-stale) must be rejected before any result is accepted.
	//     3. Legitimate retry after series rotation: once scan_series rotates
	//        away from the pass, inserting the secondary scan with the exact
	//        dispatch-bound snap-app-live must still succeed.
	freshPassID := "pass-dispatch-bound-check"
	testutil.FailErr(t, "insert fresh multi-root pass", reopenedStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID:            freshPassID,
		CanonicalPath: cpShared,
		Scanners:      []string{"lycaon-sast"},
		Trigger:       api.ScanTriggerPhaseEnter,
		RequestedAt:   clock.Now(),
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: "root-p1-shared", Incarnation: "p1-v1", ProjectID: "proj-1", CanonicalPath: cpShared},
			{RootID: "root-p1-app", Incarnation: "p1-v1", ProjectID: "proj-1", CanonicalPath: cpApp},
		},
	}))
	_, err = reopenedStore.Runs.EnsureAssessment(ctx, scanbase.AssessmentDraft{
		ID:               freshPassID,
		CanonicalPath:    cpShared,
		SourceSnapshotID: "snap-shared-live",
		RequiredScanners: []string{"lycaon-sast"},
		Target:           scanbase.TargetSelection{Kind: api.ScanTargetFull},
		Trigger:          api.ScanTriggerPhaseEnter,
	})
	testutil.FailErr(t, "EnsureAssessment fresh primary", err)
	// Before dispatch binds a snapshot for cpApp, even a listed secondary root fails closed.
	if err := reopenedStore.Runs.Insert(ctx, api.CodeScan{
		CanonicalPath:    cpApp,
		ScannerID:        "lycaon-sast",
		AssessmentID:     freshPassID,
		SourceSnapshotID: "snap-app-unbound",
		TargetKind:       api.ScanTargetFull,
		Status:           api.CodeScanStatusPending,
	}, nil, ""); err == nil {
		t.Fatal("ensureAssessmentForScan accepted secondary scan before dispatch bound its snapshot")
	}
	testutil.FailErr(t, "BindPassRootSnapshot cpApp", reopenedStore.FullPasses.BindPassRootSnapshot(ctx, freshPassID, cpApp, "snap-app-live"))
	if err := reopenedStore.Runs.Insert(ctx, api.CodeScan{
		CanonicalPath:    cpApp,
		ScannerID:        "lycaon-sast",
		AssessmentID:     freshPassID,
		SourceSnapshotID: "snap-app-stale",
		TargetKind:       api.ScanTargetFull,
		Status:           api.CodeScanStatusPending,
	}, nil, ""); err == nil {
		t.Fatal("ensureAssessmentForScan accepted stale first secondary result")
	}
	// Roots that cannot be read are reported as such, never as a scan that does not match.
	var frozen string
	testutil.FailErr(t, "read frozen roots", reopened.QueryRowContext(ctx,
		`SELECT required_roots_json FROM security_full_passes WHERE id = ?`, freshPassID).Scan(&frozen))
	setFrozen := func(value string) {
		t.Helper()
		_, err := reopened.ExecContext(ctx, `UPDATE security_full_passes SET required_roots_json = ? WHERE id = ?`, value, freshPassID)
		testutil.FailErr(t, "write frozen roots", err)
	}
	setFrozen(`{"not":"an-array"}`)
	if err := reopenedStore.Runs.Insert(ctx, api.CodeScan{
		CanonicalPath:    cpApp,
		ScannerID:        "lycaon-sast",
		AssessmentID:     freshPassID,
		SourceSnapshotID: "snap-app-live",
		TargetKind:       api.ScanTargetFull,
		Status:           api.CodeScanStatusPending,
	}, nil, ""); !errors.Is(err, scanbase.ErrCorruptPassRoots) {
		t.Fatalf("scan of a pass with unreadable roots: err = %v, want ErrCorruptPassRoots", err)
	}
	setFrozen(frozen)
	// Rotate cpApp's series away from freshPassID, then verify a legitimate retry
	// with the dispatch-bound snapshot snap-app-live succeeds.
	testutil.FailErr(t, "rotate cpApp series", reopenedStore.Series.UpsertSeries(ctx, scanbase.SeriesRow{
		CanonicalPath:  cpApp,
		ScannerID:      "lycaon-sast",
		Categories:     []api.ScanCategory{api.ScanCategorySAST},
		DesiredPassID:  "other-newer-pass",
		DispatchPassID: "",
	}))
	if err := reopenedStore.Runs.Insert(ctx, api.CodeScan{
		CanonicalPath:    cpApp,
		ScannerID:        "lycaon-sast",
		AssessmentID:     freshPassID,
		SourceSnapshotID: "snap-app-live",
		TargetKind:       api.ScanTargetFull,
		Status:           api.CodeScanStatusPending,
	}, nil, ""); err != nil {
		t.Fatalf("legitimate retry after series rotation failed: %v", err)
	}
	// Claim and discard the test-inserted retry scan so ClaimNext below sees only proj-2.
	retryClaimed, err := reopenedStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim retry scan", err)
	if retryClaimed.AssessmentID != freshPassID {
		t.Fatalf("claimed %q, want %q", retryClaimed.AssessmentID, freshPassID)
	}
	_, err = reopenedStore.Runs.MarkComplete(ctx, retryClaimed, makeFinding("fp-retry-1", "sast.retry", "main.go", 1))
	testutil.FailErr(t, "complete retry scan", err)

	// (e) Absence of cross-project claims: proj-2's workflow run on the SAME
	//     canonical path dirShared is NOT satisfied by proj-1's settled scan.
	p2Before, err := makeObligation("sess-p2", true).Status(ctx, "wf-p2", "verify")
	testutil.FailErr(t, "Status proj-2 before own scan", err)
	if p2Before.Status == api.ObligationStatusComplete {
		t.Fatalf("proj-2 workflow completed using proj-1's cross-project scan on shared path")
	}

	// Advance dirShared so proj-2 dispatches a fresh scan (never reusing passP1's
	// snapshot) and require unconditional ClaimNext + AssessmentID + MarkComplete.
	testutil.FailErr(t, "mutate dirShared for proj-2", os.WriteFile(filepath.Join(dirShared, "proj2.go"), []byte("package main\nfunc proj2() {}\n"), 0o644))
	reopenedSvc.Tick(ctx)
	p2Claimed, cErr := reopenedStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "ClaimNext proj-2", cErr)
	if p2Claimed == nil || p2Claimed.AssessmentID != passP2.ID {
		t.Fatalf("claimed %+v, want proj-2 pass %q", p2Claimed, passP2.ID)
	}
	won, mErr := reopenedStore.Runs.MarkComplete(ctx, p2Claimed, makeFinding("fp-p2-1", "sast.p2", "proj2.go", 2))
	testutil.FailErr(t, "MarkComplete proj-2", mErr)
	if !won {
		t.Fatal("MarkComplete proj-2 lost")
	}
	p2Done, gErr := reopenedStore.Reads.Get(ctx, p2Claimed.ID)
	testutil.FailErr(t, "Get p2Done", gErr)
	reopenedSvc.OnTerminal(ctx, *p2Done)

	p2After, err := makeObligation("sess-p2", true).Status(ctx, "wf-p2", "verify")
	testutil.FailErr(t, "Status proj-2 after own scan", err)
	if p2After.Status != api.ObligationStatusComplete {
		t.Fatalf("proj-2 status after own scan = %q (err=%q), want complete", p2After.Status, p2After.Error)
	}

	// (f) Unbound pass completion (no session or workflow bound): a manual/cadence
	//     pass on dirApp must persist host-level completion proofs and settle as complete.
	testutil.FailErr(t, "mutate dirApp for unbound pass", os.WriteFile(filepath.Join(dirApp, "unbound.go"), []byte("package main\nfunc unbound() {}\n"), 0o644))
	unboundPass, err := reopenedSvc.RequestFull(ctx, dirApp, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{
		ProjectID: "proj-1",
	})
	testutil.FailErr(t, "RequestFull unbound", err)
	unboundClaimed, err := reopenedStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "ClaimNext unbound", err)
	if unboundClaimed.AssessmentID != unboundPass.ID {
		t.Fatalf("unbound claimed assessment %q, want %q", unboundClaimed.AssessmentID, unboundPass.ID)
	}
	won, err = reopenedStore.Runs.MarkComplete(ctx, unboundClaimed, makeFinding("fp-unbound-1", "sast.unbound", "unbound.go", 2))
	testutil.FailErr(t, "MarkComplete unbound", err)
	if !won {
		t.Fatal("MarkComplete unbound lost")
	}
	unboundDone, err := reopenedStore.Reads.Get(ctx, unboundClaimed.ID)
	testutil.FailErr(t, "Get unboundDone", err)
	reopenedSvc.OnTerminal(ctx, *unboundDone)

	appPasses, err := reopenedStore.FullPasses.ListPassesForRoot(ctx, "root-p1-app")
	testutil.FailErr(t, "ListPassesForRoot unbound", err)
	foundUnboundComplete := false
	for _, p := range appPasses {
		if p.PassID == unboundPass.ID {
			if p.State != "settled" || !p.Complete {
				t.Fatalf("unbound pass = %+v, want state=settled complete=true", p)
			}
			foundUnboundComplete = true
		}
	}
	if !foundUnboundComplete {
		t.Fatalf("unbound pass %s not found in ListPassesForRoot", unboundPass.ID)
	}
}

func allPaths(context.Context) (func(string) bool, error) {
	return func(string) bool { return true }, nil
}

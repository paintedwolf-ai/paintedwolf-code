package cadence

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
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
	rawDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)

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
		s.RootIdentity = func(_ context.Context, projectID, cp string) (scanbase.RequiredRoot, bool) {
			switch projectID {
			case "proj-1":
				if cp == cpShared {
					return scanbase.RequiredRoot{RootID: "root-p1-shared", Incarnation: "p1-v1"}, true
				}
				if cp == cpApp {
					return scanbase.RequiredRoot{RootID: "root-p1-app", Incarnation: "p1-v1"}, true
				}
			case "proj-2":
				if cp == cpShared {
					return scanbase.RequiredRoot{RootID: "root-p2-shared", Incarnation: "p2-v1"}, true
				}
			}
			// Ambiguous canonical path with no projectID must fail closed.
			if projectID == "" && cp == cpApp {
				return scanbase.RequiredRoot{RootID: "root-p1-app", Incarnation: "p1-v1"}, true
			}
			return scanbase.RequiredRoot{}, false
		}
		s.RootIdentities = func(_ context.Context, cp string) []scanbase.RequiredRoot {
			switch cp {
			case cpShared:
				return []scanbase.RequiredRoot{
					{RootID: "root-p1-shared", Incarnation: "p1-v1"},
					{RootID: "root-p2-shared", Incarnation: "p2-v1"},
				}
			case cpApp:
				return []scanbase.RequiredRoot{
					{RootID: "root-p1-app", Incarnation: "p1-v1"},
				}
			}
			return nil
		}
		s.ProofAudience = func(_ context.Context, sessionID, _ string) string {
			return scanbase.BoundAudience(sessionID, "workflow")
		}
		// sess-a can read both proj-1 roots; sess-b is withheld on root-p1-app;
		// sess-p2 can only read proj-2's root-p2-shared.
		s.RootVisible = func(_ context.Context, sessionID, rootID string) bool {
			switch sessionID {
			case "sess-a":
				return rootID == "root-p1-shared" || rootID == "root-p1-app"
			case "sess-b":
				return rootID == "root-p1-shared"
			case "sess-p2":
				return rootID == "root-p2-shared"
			default:
				return false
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

	// Inject transient failure on OnTerminal for dirApp.
	svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
		if proof.RootID == "root-p1-app" {
			return errors.New("transient sqlite busy")
		}
		return nil
	}
	won, err := store.Runs.MarkComplete(ctx, appScan, &scanoutput.Result{})
	testutil.FailErr(t, "MarkComplete app", err)
	if !won {
		t.Fatal("MarkComplete app lost")
	}
	appDone, err := store.Reads.Get(ctx, appScan.ID)
	testutil.FailErr(t, "Get appDone", err)
	svc.OnTerminal(ctx, *appDone)

	// Clear transient failure and settle dirShared second (reordered settlement).
	svc.ProofPersistHook = nil
	won, err = store.Runs.MarkComplete(ctx, sharedScan, &scanoutput.Result{})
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
	reopened, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db", err)
	t.Cleanup(func() { _ = reopened.Close() })
	reopenedSvc, reopenedStore := newTestCadenceOn(t, clock, reopened)
	wireProjectRoots(reopenedSvc)

	makeObligation := func(sessionID string, withReconcile bool) *scanbase.WorkflowObligation {
		ob := &scanbase.WorkflowObligation{
			Reads:  reopenedStore.Reads,
			Passes: reopenedStore.FullPasses,
			Params: func(_ context.Context, _, _, _ string) (map[string]any, error) {
				return map[string]any{"categories": []any{"sast"}, "full": true, "gate": "complete"}, nil
			},
			RootsForPath: func(_ context.Context, cp string) []string {
				switch cp {
				case cpShared:
					return []string{"root-p1-shared", "root-p2-shared"}
				case cpApp:
					return []string{"root-p1-app"}
				}
				return nil
			},
			ProofAudience: func(_ context.Context, _ string) string {
				return scanbase.BoundAudience(sessionID, "workflow")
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

	// (c) Absence of cross-project claims: proj-2's workflow run on the SAME
	//     canonical path dirShared is NOT satisfied by proj-1's settled scan.
	p2Before, err := makeObligation("sess-p2", true).Status(ctx, "wf-p2", "verify")
	testutil.FailErr(t, "Status proj-2 before own scan", err)
	if p2Before.Status == api.ObligationStatusComplete {
		t.Fatalf("proj-2 workflow completed using proj-1's cross-project scan on shared path")
	}

	// Dispatch and settle proj-2's own scan on dirShared -> now proj-2 succeeds.
	reopenedSvc.Tick(ctx)
	if p2Claimed, cErr := reopenedStore.Runs.ClaimNext(ctx); cErr == nil && p2Claimed != nil {
		if p2Claimed.AssessmentID != passP2.ID {
			t.Fatalf("claimed %q, want proj-2 pass %q", p2Claimed.AssessmentID, passP2.ID)
		}
		won, mErr := reopenedStore.Runs.MarkComplete(ctx, p2Claimed, &scanoutput.Result{})
		testutil.FailErr(t, "MarkComplete proj-2", mErr)
		if !won {
			t.Fatal("MarkComplete proj-2 lost")
		}
		p2Done, gErr := reopenedStore.Reads.Get(ctx, p2Claimed.ID)
		testutil.FailErr(t, "Get p2Done", gErr)
		reopenedSvc.OnTerminal(ctx, *p2Done)
	}

	p2After, err := makeObligation("sess-p2", true).Status(ctx, "wf-p2", "verify")
	testutil.FailErr(t, "Status proj-2 after own scan", err)
	if p2After.Status != api.ObligationStatusComplete {
		t.Fatalf("proj-2 status after own scan = %q (err=%q), want complete", p2After.Status, p2After.Error)
	}
}

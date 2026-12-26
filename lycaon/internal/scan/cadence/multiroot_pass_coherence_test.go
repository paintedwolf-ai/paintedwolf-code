package cadence

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type perFolderRegistry struct {
	*scantest.MockRegistry
	byPath map[string][]string
}

func (r *perFolderRegistry) ListForProject(_ context.Context, projectDir string, categories ...api.ScanCategory) []scanbase.ScannerMeta {
	cp, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		cp = projectDir
	}
	allowed, scoped := r.byPath[cp]
	all := r.MockRegistry.List(categories...)
	if !scoped {
		return all
	}
	var out []scanbase.ScannerMeta
	for _, meta := range all {
		if slices.Contains(allowed, meta.ID) {
			out = append(out, meta)
		}
	}
	return out
}

type twoFolderFixture struct {
	svc          *Service
	store        *scanbase.SQLStore
	database     *db.Store
	clock        *testClock
	dbPath       string
	dirA, dirB   string
	pathA, pathB string
	registry     *perFolderRegistry
}

func newTwoFolderFixture(t *testing.T) *twoFolderFixture {
	t.Helper()
	f := &twoFolderFixture{
		clock:  newTestClock(),
		dbPath: filepath.Join(t.TempDir(), "two-folder.db"),
		dirA:   t.TempDir(),
		dirB:   t.TempDir(),
	}
	seedNonEmptyProject(t, f.dirA)
	seedNonEmptyProject(t, f.dirB)
	var err error
	f.pathA, err = scanbase.CanonicalPath(f.dirA)
	testutil.FailErr(t, "canonical dirA", err)
	f.pathB, err = scanbase.CanonicalPath(f.dirB)
	testutil.FailErr(t, "canonical dirB", err)
	f.registry = &perFolderRegistry{
		MockRegistry: defaultTestRegistry(),
		byPath: map[string][]string{
			f.pathA: {"lycaon-sast"},
			f.pathB: {"lycaon-sast", "lycaon-secrets"},
		},
	}
	f.open(t)
	testdbseed.InsertWorkflowRun(t, f.database, "wf-a", "sess-a", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, f.database, "wf-b", "sess-b", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "baseline dirA", f.svc.BaselineRoot(t.Context(), f.dirA))
	testutil.FailErr(t, "baseline dirB", f.svc.BaselineRoot(t.Context(), f.dirB))
	return f
}

func (f *twoFolderFixture) open(t *testing.T) {
	t.Helper()
	f.database = testdbfixture.OpenPath(t, f.dbPath)
	f.svc, f.store = newTestCadenceOn(t, f.clock, f.database)
	f.svc.Registry = f.registry
	f.svc.Triggers.Registry = f.registry
	f.svc.RootIdentity = func(_ context.Context, projectID, cp string) (scanbase.RequiredRoot, bool, error) {
		if projectID != "proj-two" {
			return scanbase.RequiredRoot{}, false, nil
		}
		switch cp {
		case f.pathA:
			return scanbase.RequiredRoot{RootID: "root-a", Incarnation: "v1"}, true, nil
		case f.pathB:
			return scanbase.RequiredRoot{RootID: "root-b", Incarnation: "v1"}, true, nil
		default:
			return scanbase.RequiredRoot{}, false, nil
		}
	}
	f.svc.RootVisible = func(_ context.Context, sessionID, rootID string) (bool, error) {
		switch sessionID {
		case "sess-a":
			return rootID == "root-a" || rootID == "root-b", nil
		case "sess-b":
			return rootID == "root-a", nil
		default:
			return false, nil
		}
	}
}

func (f *twoFolderFixture) restart(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "close db", f.database.Close())
	f.open(t)
}

func (f *twoFolderFixture) requestAll(t *testing.T, runID, sessionID string, scannerIDs []string) scanbase.FullPass {
	t.Helper()
	pass, err := f.svc.RequestFull(t.Context(), f.dirA, scannerIDs, api.ScanTriggerPhaseEnter, scanbase.FullScanContext{
		WorkflowRunID:       runID,
		SessionID:           sessionID,
		ProjectID:           "proj-two",
		AdditionalRootPaths: []string{f.dirB},
	})
	testutil.FailErr(t, "RequestFull", err)
	return pass
}

type pairKey struct {
	path, scanner string
}

func (f *twoFolderFixture) claimPassScans(t *testing.T, passID string, want int) map[pairKey]*api.CodeScan {
	t.Helper()
	out := make(map[pairKey]*api.CodeScan, want)
	for range want {
		claimed, err := f.store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "ClaimNext", err)
		if claimed == nil || claimed.AssessmentID != passID {
			t.Fatalf("claimed %+v, want scan of pass %s", claimed, passID)
		}
		out[pairKey{path: claimed.CanonicalPath, scanner: claimed.ScannerID}] = claimed
	}
	return out
}

func (f *twoFolderFixture) completeScan(t *testing.T, scan *api.CodeScan, coverage api.ScanCoverageStatus) {
	t.Helper()
	won, err := f.store.Runs.FinalizeCompleteJSON(t.Context(), scan, []byte("{}"), nil, nil, coverage)
	testutil.FailErr(t, "FinalizeCompleteJSON", err)
	if !won {
		t.Fatalf("FinalizeCompleteJSON lost for %s", scan.ID)
	}
	done, err := f.store.Reads.Get(t.Context(), scan.ID)
	testutil.FailErr(t, "Get completed scan", err)
	f.svc.OnTerminal(t.Context(), *done)
}

func (f *twoFolderFixture) failScan(t *testing.T, scan *api.CodeScan, msg string) {
	t.Helper()
	won, err := f.store.Runs.FinalizeFailure(t.Context(), scan, api.CodeScanStatusFailed, "scanner_failed", msg)
	testutil.FailErr(t, "FinalizeFailure", err)
	if !won {
		t.Fatalf("FinalizeFailure lost for %s", scan.ID)
	}
	done, err := f.store.Reads.Get(t.Context(), scan.ID)
	testutil.FailErr(t, "Get failed scan", err)
	f.svc.OnTerminal(t.Context(), *done)
}

func (f *twoFolderFixture) gateStatus(t *testing.T, runID, sessionID, gate string) api.WorkflowRunObligation {
	t.Helper()
	obligation := &scanbase.WorkflowObligation{
		Reads:           f.store.Reads,
		Passes:          f.store.FullPasses,
		ReconcileProofs: f.svc.ReconcilePassRootProofs,
		Params: func(_ context.Context, _, _, _ string) (map[string]any, error) {
			return map[string]any{"categories": []any{"security"}, "full": true, "gate": gate}, nil
		},
		Runs: func(_ context.Context, id string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: id, SessionID: sessionID}, nil
		},
	}
	got, err := obligation.Status(t.Context(), runID, "survey")
	testutil.FailErr(t, "obligation.Status "+gate, err)
	return got
}

func TestMultiRootPassProgressAndOverviewFollowEveryFolderAndOrder(t *testing.T) {
	orders := []struct {
		name string
		seq  []pairKey
	}{
		{name: "primary first then secondary"},
		{name: "secondary first then primary"},
		{name: "secondary-only scanner last"},
	}
	for i := range orders {
		t.Run(orders[i].name, func(t *testing.T) {
			f := newTwoFolderFixture(t)
			kASast := pairKey{path: f.pathA, scanner: "lycaon-sast"}
			kBSast := pairKey{path: f.pathB, scanner: "lycaon-sast"}
			kBSecrets := pairKey{path: f.pathB, scanner: "lycaon-secrets"}
			switch i {
			case 0:
				orders[i].seq = []pairKey{kASast, kBSast, kBSecrets}
			case 1:
				orders[i].seq = []pairKey{kBSecrets, kBSast, kASast}
			case 2:
				orders[i].seq = []pairKey{kBSast, kASast, kBSecrets}
			}

			pass := f.requestAll(t, "wf-a", "sess-a", nil)
			if len(pass.Members) != 3 {
				t.Fatalf("pass members = %d, want 3 (folder, scanner) pairs: %+v", len(pass.Members), pass.Members)
			}
			scans := f.claimPassScans(t, pass.ID, 3)

			for step, key := range orders[i].seq {
				f.completeScan(t, scans[key], api.ScanCoverageComplete)
				cur, err := f.store.FullPasses.FullPass(t.Context(), pass.ID)
				testutil.FailErr(t, "read pass", err)
				overview, err := f.svc.SecurityOverview(t.Context(), f.dirA, nil)
				testutil.FailErr(t, "overview", err)

				if step < len(orders[i].seq)-1 {
					if cur.Finished() {
						t.Fatalf("step %d (%+v): pass reported finished while another folder/scanner still runs", step, key)
					}
					if overview.Running == nil || overview.Running.AssessmentID != pass.ID || overview.LastFull != nil {
						t.Fatalf("step %d: overview running=%v last=%v, want running=%s last=nil", step, overview.Running, overview.LastFull, pass.ID)
					}
					for _, gate := range []string{"results_available", "complete"} {
						if st := f.gateStatus(t, "wf-a", "sess-a", gate); st.Status != api.ObligationStatusPending {
							t.Fatalf("step %d gate %s = %q, want pending", step, gate, st.Status)
						}
					}
					continue
				}
				if !cur.Finished() || cur.Wire().CoverageStatus != api.ScanCoverageComplete {
					t.Fatalf("final pass finished=%v coverage=%q, want finished complete", cur.Finished(), cur.Wire().CoverageStatus)
				}
				if overview.Running != nil || overview.LastFull == nil || overview.LastFull.CoverageStatus != api.ScanCoverageComplete {
					t.Fatalf("final overview running=%v last=%+v, want finished complete", overview.Running, overview.LastFull)
				}
				for _, gate := range []string{"results_available", "complete"} {
					if st := f.gateStatus(t, "wf-a", "sess-a", gate); st.Status != api.ObligationStatusComplete {
						t.Fatalf("final gate %s = %q (err=%q), want complete", gate, st.Status, st.Error)
					}
				}
			}
		})
	}
}

func TestMultiRootPassFailedSecondaryFolderReflectedInPassOverviewAndGates(t *testing.T) {
	for _, failKey := range []string{"lycaon-sast", "lycaon-secrets"} {
		t.Run("secondary_"+failKey+"_fails", func(t *testing.T) {
			f := newTwoFolderFixture(t)
			pass := f.requestAll(t, "wf-a", "sess-a", nil)
			scans := f.claimPassScans(t, pass.ID, 3)

			f.completeScan(t, scans[pairKey{f.pathA, "lycaon-sast"}], api.ScanCoverageComplete)
			if failKey == "lycaon-sast" {
				f.failScan(t, scans[pairKey{f.pathB, "lycaon-sast"}], "secondary sast failed")
				f.completeScan(t, scans[pairKey{f.pathB, "lycaon-secrets"}], api.ScanCoverageComplete)
			} else {
				f.completeScan(t, scans[pairKey{f.pathB, "lycaon-sast"}], api.ScanCoverageComplete)
				f.failScan(t, scans[pairKey{f.pathB, "lycaon-secrets"}], "secondary secrets failed")
			}

			cur, err := f.store.FullPasses.FullPass(t.Context(), pass.ID)
			testutil.FailErr(t, "read pass", err)
			if !cur.Finished() {
				t.Fatal("pass should be finished once all pairs are terminal")
			}
			if cov := cur.Wire().CoverageStatus; cov != api.ScanCoveragePartial {
				t.Fatalf("pass coverage = %q, want partial when a secondary scanner failed", cov)
			}
			overview, err := f.svc.SecurityOverview(t.Context(), f.dirA, nil)
			testutil.FailErr(t, "overview", err)
			if overview.LastFull == nil || overview.LastFull.CoverageStatus != api.ScanCoveragePartial || overview.Coverage != api.ScanCoveragePartial {
				t.Fatalf("overview coverage=%q last=%+v, want partial", overview.Coverage, overview.LastFull)
			}
			for _, gate := range []string{"results_available", "complete"} {
				if st := f.gateStatus(t, "wf-a", "sess-a", gate); st.Status != api.ObligationStatusFailed {
					t.Fatalf("gate %s = %q, want failed", gate, st.Status)
				}
			}
		})
	}
}

func TestMultiRootPassJoinChecksAllFoldersScanners(t *testing.T) {
	f := newTwoFolderFixture(t)
	narrow := f.requestAll(t, "wf-a", "sess-a", []string{"lycaon-sast"})

	// Requesting all scanners needs (dirB, lycaon-secrets), which narrow does not cover.
	wider := f.requestAll(t, "wf-b", "sess-b", nil)
	if wider.ID == narrow.ID {
		t.Fatalf("wider multi-folder request joined pass %s that does not cover (dirB, lycaon-secrets)", narrow.ID)
	}

	// Requesting only lycaon-sast across both folders is covered by the wider running pass.
	joined := f.requestAll(t, "wf-a", "sess-a", []string{"lycaon-sast"})
	if joined.ID != wider.ID {
		t.Fatalf("narrower request started %s instead of joining covering pass %s", joined.ID, wider.ID)
	}
}

func TestStoredPassResultsAvailableGateAcceptsPartialAndChecksProofs(t *testing.T) {
	t.Run("partial_coverage_stored_pass", func(t *testing.T) {
		f := newTwoFolderFixture(t)
		pass := f.requestAll(t, "wf-a", "sess-a", nil)
		// Also bind sess-b (which cannot see root-b) to the same pass.
		if joined := f.requestAll(t, "wf-b", "sess-b", nil); joined.ID != pass.ID {
			t.Fatalf("sess-b started %s instead of joining %s", joined.ID, pass.ID)
		}
		scans := f.claimPassScans(t, pass.ID, 3)
		f.completeScan(t, scans[pairKey{f.pathA, "lycaon-sast"}], api.ScanCoverageComplete)
		f.completeScan(t, scans[pairKey{f.pathB, "lycaon-sast"}], api.ScanCoverageComplete)
		f.completeScan(t, scans[pairKey{f.pathB, "lycaon-secrets"}], api.ScanCoveragePartial)
		f.restart(t)

		// results_available gate accepts usable partial results for authorized sess-a.
		resultsGate := f.gateStatus(t, "wf-a", "sess-a", "results_available")
		if resultsGate.Status != api.ObligationStatusComplete {
			t.Fatalf("results_available gate for sess-a = %q (err=%q), want complete", resultsGate.Status, resultsGate.Error)
		}
		if cov, _ := resultsGate.Detail["coverage_status"].(api.ScanCoverageStatus); cov != api.ScanCoveragePartial {
			t.Fatalf("results_available detail coverage_status = %v, want partial", resultsGate.Detail["coverage_status"])
		}

		// complete gate still refuses partial coverage.
		completeGate := f.gateStatus(t, "wf-a", "sess-a", "complete")
		if completeGate.Status != api.ObligationStatusFailed {
			t.Fatalf("complete gate = %q (err=%q), want failed", completeGate.Status, completeGate.Error)
		}

		// results_available gate still enforces recipient visibility (sess-b cannot see root-b).
		withheldGate := f.gateStatus(t, "wf-b", "sess-b", "results_available")
		if withheldGate.Status != api.ObligationStatusFailed || !strings.Contains(withheldGate.Error, "withheld_scope") {
			t.Fatalf("results_available gate for sess-b = %q (err=%q), want failed withheld_scope", withheldGate.Status, withheldGate.Error)
		}

		// Overview and pass wire still report partial coverage.
		overview, err := f.svc.SecurityOverview(t.Context(), f.dirA, nil)
		testutil.FailErr(t, "overview", err)
		if overview.LastFull == nil || overview.LastFull.CoverageStatus != api.ScanCoveragePartial {
			t.Fatalf("overview last=%+v, want partial", overview.LastFull)
		}

		// Stored proof for root-b still names partial coverage (Complete=false).
		proofs, err := f.store.FullPasses.ListPassRootProofs(t.Context(), pass.ID)
		testutil.FailErr(t, "ListPassRootProofs", err)
		sawPartialProof := false
		for _, pr := range proofs {
			if pr.RootID == "root-b" && pr.Audience == scanbase.SessionProofAudience("sess-a") {
				if pr.Complete || pr.Withheld {
					t.Fatalf("root-b proof = %+v, want Complete=false Withheld=false", pr)
				}
				sawPartialProof = true
			}
		}
		if !sawPartialProof {
			t.Fatalf("missing root-b proof for sess-a: %+v", proofs)
		}
	})

	t.Run("unavailable_coverage_rejected_by_results_available", func(t *testing.T) {
		f := newTwoFolderFixture(t)
		pass := f.requestAll(t, "wf-a", "sess-a", nil)
		scans := f.claimPassScans(t, pass.ID, 3)
		f.completeScan(t, scans[pairKey{f.pathA, "lycaon-sast"}], api.ScanCoverageComplete)
		f.completeScan(t, scans[pairKey{f.pathB, "lycaon-sast"}], api.ScanCoverageComplete)
		f.completeScan(t, scans[pairKey{f.pathB, "lycaon-secrets"}], api.ScanCoverageUnavailable)
		f.restart(t)

		got := f.gateStatus(t, "wf-a", "sess-a", "results_available")
		if got.Status != api.ObligationStatusFailed {
			t.Fatalf("results_available with unavailable coverage = %q (err=%q), want failed", got.Status, got.Error)
		}
	})
}

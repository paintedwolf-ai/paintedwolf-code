package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type perFolderRegistry struct {
	*scantest.MockRegistry
	byPath map[string][]string
}

func (r *perFolderRegistry) SelectForProject(_ context.Context, projectDir string, categories ...api.ScanCategory) scanbase.Selection {
	cp, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		cp = projectDir
	}
	allowed, scoped := r.byPath[cp]
	all, err := r.List(categories...)
	if err != nil {
		return scanbase.UnreadSelection(nil, err)
	}
	if !scoped {
		return scanbase.ReadSelection(all)
	}
	var out []scanbase.ScannerMeta
	for _, meta := range all {
		if slices.Contains(allowed, meta.ID) {
			out = append(out, meta)
		}
	}
	return scanbase.ReadSelection(out)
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
	return newTwoFolderFixtureWithSecondName(t, "")
}

func newTwoFolderFixtureWithSecondName(t *testing.T, secondName string) *twoFolderFixture {
	t.Helper()
	dirB := t.TempDir()
	if secondName != "" {
		dirB = filepath.Join(dirB, secondName)
		testutil.FailErr(t, "mkdir second folder", os.MkdirAll(dirB, 0o700))
	}
	f := &twoFolderFixture{
		clock:  newTestClock(),
		dbPath: filepath.Join(t.TempDir(), "two-folder.db"),
		dirA:   t.TempDir(),
		dirB:   dirB,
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

func (f *twoFolderFixture) completeScanWithFailingPassLookup(t *testing.T, scan *api.CodeScan, coverage api.ScanCoverageStatus) {
	t.Helper()
	won, err := f.store.Runs.FinalizeCompleteJSON(t.Context(), scan, []byte("{}"), nil, nil, coverage)
	testutil.FailErr(t, "FinalizeCompleteJSON", err)
	if !won {
		t.Fatalf("FinalizeCompleteJSON lost for %s", scan.ID)
	}
	done, err := f.store.Reads.Get(t.Context(), scan.ID)
	testutil.FailErr(t, "Get completed scan", err)
	f.onTerminalWithFailingPassLookup(t, *done)
}

func (f *twoFolderFixture) failScanWithFailingPassLookup(t *testing.T, scan *api.CodeScan, msg string) {
	t.Helper()
	won, err := f.store.Runs.FinalizeFailure(t.Context(), scan, api.CodeScanStatusFailed, "scanner_failed", msg)
	testutil.FailErr(t, "FinalizeFailure", err)
	if !won {
		t.Fatalf("FinalizeFailure lost for %s", scan.ID)
	}
	done, err := f.store.Reads.Get(t.Context(), scan.ID)
	testutil.FailErr(t, "Get failed scan", err)
	f.onTerminalWithFailingPassLookup(t, *done)
}

func (f *twoFolderFixture) onTerminalWithFailingPassLookup(t *testing.T, done api.CodeScan) {
	t.Helper()
	closedDB := testdbfixture.Open(t, "closed-pass-lookup.db")
	testutil.FailErr(t, "close temp db", closedDB.Close())
	saved := f.svc.fullPasses
	f.svc.fullPasses = scanbase.NewSQLStore(closedDB).FullPasses
	f.svc.OnTerminal(t.Context(), done)
	f.svc.fullPasses = saved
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
				overview, err := f.svc.SecurityOverview(t.Context(), f.dirA, nil, []string{f.dirA, f.dirB})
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
			overview, err := f.svc.SecurityOverview(t.Context(), f.dirA, nil, []string{f.dirA, f.dirB})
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
		overview, err := f.svc.SecurityOverview(t.Context(), f.dirA, nil, []string{f.dirA, f.dirB})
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

func TestOwedProofsRecoverAfterRestartWithoutNewScan(t *testing.T) {
	f := newTwoFolderFixture(t)

	// Earlier complete assessment P1.
	p1 := f.requestAll(t, "wf-a", "sess-a", nil)
	p1Scans := f.claimPassScans(t, p1.ID, 3)
	for _, sc := range p1Scans {
		f.completeScan(t, sc, api.ScanCoverageComplete)
	}

	// Change both folders so P2 starts fresh scans rather than reusing P1's.
	testutil.FailErr(t, "change dirA", os.WriteFile(filepath.Join(f.dirA, "p2.go"), []byte("package main\nfunc p2A() {}\n"), 0o644))
	testutil.FailErr(t, "change dirB", os.WriteFile(filepath.Join(f.dirB, "p2.go"), []byte("package main\nfunc p2B() {}\n"), 0o644))

	p2 := f.requestAll(t, "wf-a", "sess-a", nil)
	if p2.ID == p1.ID {
		t.Fatalf("expected new pass P2, got P1 %s", p1.ID)
	}
	p2Scans := f.claimPassScans(t, p2.ID, 3)
	scanIDsBeforeRestart := make([]string, 0, len(p2Scans))
	for _, sc := range p2Scans {
		scanIDsBeforeRestart = append(scanIDsBeforeRestart, sc.ID)
	}
	slices.Sort(scanIDsBeforeRestart)

	// Fail storing once for the host and once for the chat on root-a,
	// and fail the PassIDsForScan SQL lookup once on root-b's last scan.
	hostFailed, chatFailed := false, false
	f.svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
		if proof.PassID != p2.ID || proof.RootID != "root-a" {
			return nil
		}
		if proof.Audience == scanbase.PassCompletionAudience && !hostFailed {
			hostFailed = true
			return errors.New("transient host proof store error")
		}
		if proof.Audience == scanbase.SessionProofAudience("sess-a") && !chatFailed {
			chatFailed = true
			return errors.New("transient chat proof store error")
		}
		return nil
	}
	lastRootBScan := p2Scans[pairKey{f.pathB, "lycaon-secrets"}]

	f.completeScan(t, p2Scans[pairKey{f.pathA, "lycaon-sast"}], api.ScanCoverageComplete)
	f.completeScan(t, p2Scans[pairKey{f.pathB, "lycaon-sast"}], api.ScanCoverageComplete)
	// Point fullPasses at a closed database during OnTerminal so PassIDsForScan
	// fails without altering the main database.
	f.completeScanWithFailingPassLookup(t, lastRootBScan, api.ScanCoverageComplete)
	if !hostFailed || !chatFailed {
		t.Fatalf("faults injected: host=%v chat=%v, want all true", hostFailed, chatFailed)
	}

	// Restart with fresh in-memory state; owed proofs must come from the database.
	f.restart(t)

	checkOwedAndGap := func(label string) {
		t.Helper()
		owed, err := f.store.FullPasses.OwedPassProofs(t.Context(), "")
		testutil.FailErr(t, label+" OwedPassProofs", err)
		if !slices.ContainsFunc(owed, func(o scanbase.OwedPassProof) bool { return o.PassID == p2.ID }) {
			t.Fatalf("%s: owed proofs = %+v, want entries for %s", label, owed, p2.ID)
		}

		readers := &recordrelations.Readers{}
		prov := &scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}
		prov.BindRoot(readers, scanrecords.RootScope{
			Readable:        allPaths,
			ProjectID:       "proj-two",
			RootID:          "root-a",
			RootIncarnation: "v1",
			CanonicalPath:   f.pathA,
			Audience:        scanbase.SessionProofAudience("sess-a"),
		}, "sess-a")
		prov.BindSession(readers, func(context.Context) (scanrecords.SessionSummaryScope, error) {
			return scanrecords.SessionSummaryScope{
				Authorized: true,
				ProjectID:  "proj-two",
				Folders: []scanfindings.InventoryScope{
					{RootPath: f.pathA},
					{RootPath: f.pathB},
				},
			}, nil
		})

		current, answer, err := recordtest.Query(t.Context(), readers, false, "SELECT pass_id FROM scan_current_assessment")
		testutil.FailErr(t, label+" scan_current_assessment", err)
		if current != p1.ID {
			t.Fatalf("%s: current assessment = %q, want earlier pass %s", label, current, p1.ID)
		}
		if !slices.ContainsFunc(answer.Coverage, func(g recordrelations.CoverageEntry) bool {
			return g.Reason == recordrelations.ReasonSettling && g.Subject == p2.ID
		}) {
			t.Fatalf("%s: current assessment gaps = %+v, want settling gap for %s", label, answer.Coverage, p2.ID)
		}

		_, statusGaps, err := readers.ScanStatus(t.Context(), recordrelations.Request{
			Equal: map[string]any{"current_assessment": int64(1)},
		})
		testutil.FailErr(t, label+" ScanStatus", err)
		if !slices.ContainsFunc(statusGaps, func(g recordrelations.Incomplete) bool {
			return g.Reason == recordrelations.ReasonSettling && g.Subject == p2.ID
		}) {
			t.Fatalf("%s: scan_status gaps = %+v, want settling gap for %s", label, statusGaps, p2.ID)
		}
	}

	checkOwedAndGap("immediately after restart")

	// A proof that fails to store again stays owed and keeps the gap.
	f.svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
		if proof.PassID == p2.ID && proof.RootID == "root-b" {
			return errors.New("still failing to store root-b proof")
		}
		return nil
	}
	f.svc.Tick(t.Context())
	checkOwedAndGap("after failed reconcile")

	// Next scheduler round stores the remaining owed proofs without starting any new scan.
	f.svc.ProofPersistHook = nil
	f.svc.Tick(t.Context())

	owedAfter, err := f.store.FullPasses.OwedPassProofs(t.Context(), "")
	testutil.FailErr(t, "OwedPassProofs after reconcile", err)
	if len(owedAfter) != 0 {
		t.Fatalf("owed proofs after reconcile = %+v, want empty", owedAfter)
	}

	scansAfter, err := f.store.FullPasses.PassScans(t.Context(), p2.ID)
	testutil.FailErr(t, "PassScans after reconcile", err)
	scanIDsAfter := make([]string, 0, len(scansAfter))
	for _, sc := range scansAfter {
		scanIDsAfter = append(scanIDsAfter, sc.ID)
	}
	slices.Sort(scanIDsAfter)
	if !slices.Equal(scanIDsAfter, scanIDsBeforeRestart) {
		t.Fatalf("P2 scans changed after restart: got %v, want %v", scanIDsAfter, scanIDsBeforeRestart)
	}

	// P2 is now the current assessment with no gaps, and the workflow gate completes.
	readers := &recordrelations.Readers{}
	prov := &scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-two",
		RootID:          "root-a",
		RootIncarnation: "v1",
		CanonicalPath:   f.pathA,
		Audience:        scanbase.SessionProofAudience("sess-a"),
	}, "sess-a")
	curRows, curGaps, err := readers.ScanCurrentAssessment(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "ScanCurrentAssessment after reconcile", err)
	if len(curRows) != 1 || curRows[0].PassId != p2.ID || len(curGaps) != 0 {
		t.Fatalf("current assessment after reconcile = %+v gaps=%+v, want %s with no gaps", curRows, curGaps, p2.ID)
	}
	if st := f.gateStatus(t, "wf-a", "sess-a", "complete"); st.Status != api.ObligationStatusComplete {
		t.Fatalf("complete gate after reconcile = %q (err=%q), want complete", st.Status, st.Error)
	}
}

func TestOwedPassProofsInvariantAcrossSequences(t *testing.T) {
	cases := []struct {
		name         string
		bindSecond   bool
		coverageB    api.ScanCoverageStatus
		failB        bool
		dropHostA    bool
		dropChatA    bool
		dropReadB    bool
		restartFirst bool
	}{
		{name: "host_only_fault_complete", dropHostA: true, coverageB: api.ScanCoverageComplete},
		{name: "chat_only_fault_complete", dropChatA: true, coverageB: api.ScanCoverageComplete},
		{name: "read_fault_two_sessions_partial", bindSecond: true, dropReadB: true, coverageB: api.ScanCoveragePartial, restartFirst: true},
		{name: "all_faults_with_failed_scan", bindSecond: true, dropHostA: true, dropChatA: true, dropReadB: true, failB: true, restartFirst: true},
		{name: "host_and_chat_fault_partial_restart", dropHostA: true, dropChatA: true, coverageB: api.ScanCoveragePartial, restartFirst: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newTwoFolderFixture(t)
			pass := f.requestAll(t, "wf-a", "sess-a", nil)
			if tc.bindSecond {
				if joined := f.requestAll(t, "wf-b", "sess-b", nil); joined.ID != pass.ID {
					t.Fatalf("sess-b started %s instead of joining %s", joined.ID, pass.ID)
				}
			}
			scans := f.claimPassScans(t, pass.ID, 3)
			scanIDs := make([]string, 0, len(scans))
			for _, sc := range scans {
				scanIDs = append(scanIDs, sc.ID)
			}
			slices.Sort(scanIDs)

			var hostDropped, chatDropped bool
			f.svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
				if proof.PassID != pass.ID || proof.RootID != "root-a" {
					return nil
				}
				if tc.dropHostA && proof.Audience == scanbase.PassCompletionAudience && !hostDropped {
					hostDropped = true
					return errors.New("injected host fault")
				}
				if tc.dropChatA && proof.Audience == scanbase.SessionProofAudience("sess-a") && !chatDropped {
					chatDropped = true
					return errors.New("injected chat fault")
				}
				return nil
			}
			lastB := scans[pairKey{f.pathB, "lycaon-secrets"}]

			f.completeScan(t, scans[pairKey{f.pathA, "lycaon-sast"}], api.ScanCoverageComplete)
			f.completeScan(t, scans[pairKey{f.pathB, "lycaon-sast"}], api.ScanCoverageComplete)
			if tc.failB {
				if tc.dropReadB {
					f.failScanWithFailingPassLookup(t, lastB, "secondary failed")
				} else {
					f.failScan(t, lastB, "secondary failed")
				}
			} else if tc.dropReadB {
				f.completeScanWithFailingPassLookup(t, lastB, tc.coverageB)
			} else {
				f.completeScan(t, lastB, tc.coverageB)
			}
			if tc.restartFirst {
				f.restart(t)
			}
			f.svc.ProofPersistHook = nil

			assertAgreement := func(phase string) []scanbase.OwedPassProof {
				t.Helper()
				allOwed, err := f.store.FullPasses.OwedPassProofs(t.Context(), "")
				testutil.FailErr(t, phase+" OwedPassProofs(all)", err)
				passOwed, err := f.store.FullPasses.OwedPassProofs(t.Context(), pass.ID)
				testutil.FailErr(t, phase+" OwedPassProofs(pass)", err)
				if !slices.Equal(allOwed, passOwed) {
					t.Fatalf("%s: all owed %+v != pass owed %+v", phase, allOwed, passOwed)
				}
				listed, err := f.store.FullPasses.ListPassesWithScansForProject(t.Context(), "proj-two", scanbase.PassStatusOptions{})
				testutil.FailErr(t, phase+" list passes", err)
				idx := slices.IndexFunc(listed, func(p scanbase.PassWithScans) bool { return p.Pass.PassID == pass.ID })
				if idx < 0 {
					t.Fatalf("%s: pass %s missing from its project", phase, pass.ID)
				}
				if listed[idx].Pass.ProofsOwed != int64(len(passOwed)) {
					t.Fatalf("%s: pass ProofsOwed=%d != query len=%d (%+v)", phase, listed[idx].Pass.ProofsOwed, len(passOwed), passOwed)
				}
				return passOwed
			}

			before := assertAgreement("before round")
			if len(before) == 0 {
				t.Fatal("expected at least one owed proof before scheduler round")
			}

			var repaired []scanbase.OwedPassProof
			f.svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
				path := f.pathA
				if proof.RootID == "root-b" {
					path = f.pathB
				}
				repaired = append(repaired, scanbase.OwedPassProof{
					PassID:        proof.PassID,
					CanonicalPath: path,
					Audience:      proof.Audience,
				})
				return nil
			}
			f.svc.Tick(t.Context())
			f.svc.ProofPersistHook = nil

			for _, item := range before {
				if !slices.Contains(repaired, item) {
					t.Fatalf("owed proof %+v was not repaired by scheduler round (repaired=%+v)", item, repaired)
				}
			}
			after := assertAgreement("after round")
			if len(after) != 0 {
				t.Fatalf("expected zero owed proofs after storing round, got %+v", after)
			}

			scansAfter, err := f.store.FullPasses.PassScans(t.Context(), pass.ID)
			testutil.FailErr(t, "PassScans after round", err)
			gotIDs := make([]string, 0, len(scansAfter))
			for _, sc := range scansAfter {
				gotIDs = append(gotIDs, sc.ID)
			}
			slices.Sort(gotIDs)
			if !slices.Equal(gotIDs, scanIDs) {
				t.Fatalf("scans changed during proof repair: got %v, want %v", gotIDs, scanIDs)
			}
		})
	}
}

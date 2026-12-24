package cadence

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// projectScanners selects scanners per root.
type projectScanners struct {
	*scantest.MockRegistry
	byPath map[string][]string
}

func (r *projectScanners) ListForProject(_ context.Context, dir string, categories ...api.ScanCategory) []scanbase.ScannerMeta {
	return slices.DeleteFunc(r.List(categories...), func(m scanbase.ScannerMeta) bool {
		return !slices.Contains(r.byPath[dir], m.ID)
	})
}

type passFixture struct {
	svc      *Service
	store    *scanbase.SQLStore
	registry *projectScanners
	paths    map[string]string
}

const (
	passSession = "sess-a"
	passRun     = "wf-a"
	passProject = "proj-a"
)

// newPassFixture attaches one root per entry; scanners names what each selects.
func newPassFixture(t *testing.T, scanners map[string][]string) *passFixture {
	t.Helper()
	rawDB := testdbfixture.Open(t, "pass-answers.db")
	testdbseed.InsertWorkflowRun(t, rawDB, passRun, passSession, testdbseed.DefaultProjectID)
	svc, store := newTestCadenceOn(t, newTestClock(), rawDB)
	f := &passFixture{svc: svc, store: store, paths: map[string]string{},
		registry: &projectScanners{MockRegistry: defaultTestRegistry(), byPath: map[string][]string{}}}
	svc.Registry = f.registry
	identity := func(path string) (scanbase.RequiredRoot, bool) {
		for rootID, cp := range f.paths {
			if cp == path {
				return scanbase.RequiredRoot{RootID: rootID, Incarnation: "inc-" + rootID, ProjectID: passProject}, true
			}
		}
		return scanbase.RequiredRoot{}, false
	}
	svc.RootIdentity = func(_ context.Context, _, path string) (scanbase.RequiredRoot, bool) { return identity(path) }
	for rootID, ids := range scanners {
		dir := t.TempDir()
		seedNonEmptyProject(t, dir)
		canonical, err := scanbase.CanonicalPath(dir)
		testutil.FailErr(t, "canonical path", err)
		f.paths[rootID] = canonical
		f.registry.byPath[canonical] = ids
		testutil.FailErr(t, "attach "+rootID, svc.BaselineRoot(t.Context(), canonical))
	}
	return f
}

// occupy gives a root's scanner other work, so a pass has to wait for it.
func (f *passFixture) occupy(t *testing.T, rootID, scannerID string) {
	t.Helper()
	busy := authorityScan("busy-"+rootID, "busy-"+rootID, f.paths[rootID], "busy-snapshot", scannerID, api.ScanTargetPaths, nil)
	busy.Trigger = api.ScanTriggerWriteBurst
	testutil.FailErr(t, "occupy "+scannerID, f.store.Runs.Insert(t.Context(), busy, []string{"main.go"}, ""))
}

func (f *passFixture) request(t *testing.T, primary string, extra ...string) scanbase.FullPass {
	t.Helper()
	bind := scanbase.FullScanContext{WorkflowRunID: passRun, SessionID: passSession, ProjectID: passProject}
	for _, rootID := range extra {
		bind.AdditionalRootPaths = append(bind.AdditionalRootPaths, f.paths[rootID])
	}
	pass, err := f.svc.RequestFull(t.Context(), f.paths[primary], nil, api.ScanTriggerPhaseEnter, bind)
	testutil.FailErr(t, "request pass", err)
	return pass
}

// proofs returns the session's stored proof of each root.
func (f *passFixture) proofs(t *testing.T, passID string) map[string]scanbase.PassRootProof {
	t.Helper()
	stored, err := f.store.FullPasses.ListPassRootProofs(t.Context(), passID)
	testutil.FailErr(t, "list proofs", err)
	out := map[string]scanbase.PassRootProof{}
	for _, proof := range stored {
		if proof.Audience == scanbase.SessionProofAudience(passSession) {
			out[proof.RootID] = proof
		}
	}
	return out
}

func (f *passFixture) totals(t *testing.T, passID, rootID string) []recordrelations.ScanTotalsForPassRow {
	t.Helper()
	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}).BindRoot(readers, scanrecords.RootScope{
		Readable: allPaths, ProjectID: passProject, RootID: rootID, RootIncarnation: "inc-" + rootID,
		CanonicalPath: f.paths[rootID], Audience: scanbase.SessionProofAudience(passSession),
	}, passSession)
	rows, _, err := readers.ScanTotalsForPass(t.Context(), recordrelations.Request{Equal: map[string]any{"pass_id": passID}})
	testutil.FailErr(t, "scan totals for pass", err)
	if len(rows) == 0 {
		t.Fatalf("root %s has no totals for pass %s", rootID, passID)
	}
	return rows
}

func (f *passFixture) gate(t *testing.T) api.WorkflowRunObligation {
	t.Helper()
	obligation := &scanbase.WorkflowObligation{
		Reads: f.store.Reads, Passes: f.store.FullPasses, ReconcileProofs: f.svc.ReconcilePassRootProofs,
		Params: func(context.Context, string, string, string) (map[string]any, error) {
			return map[string]any{"full": true, "gate": "complete"}, nil
		},
		RootForPath: func(ctx context.Context, path string) (string, bool) {
			root, ok := f.svc.RootIdentity(ctx, "", path)
			return root.RootID, ok
		},
		Runs: func(_ context.Context, runID string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: runID, SessionID: passSession}, nil
		},
	}
	status, err := obligation.Status(t.Context(), passRun, "verify")
	testutil.FailErr(t, "gate status", err)
	return status
}

// A root is answered only when every scanner the pass wanted there completed.
// The stored proof, the SQL answer and the workflow gate all say so, for the
// pass's own root and for a root with scanners of its own.
func TestPassRootNeedsEveryWantedScanner(t *testing.T) {
	const kept, dropped = "lycaon-sast", "lycaon-secrets"
	for _, tc := range []struct {
		name, short string
		// busy delays the short root long enough to drop a scanner from it.
		busy string
		drop bool
	}{
		{"every scanner ran", "root-extra", kept, false},
		{"pass root lost a scanner", "root-main", kept, true},
		{"extra root lost a scanner", "root-extra", dropped, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanners := map[string][]string{"root-main": {kept}, "root-extra": {kept}}
			scanners[tc.short] = []string{kept, dropped}
			f := newPassFixture(t, scanners)
			f.occupy(t, tc.short, tc.busy)
			if tc.short == "root-main" {
				// The pass starts at its own root.
				f.occupy(t, "root-extra", kept)
			}
			pass := f.request(t, "root-main", "root-extra")
			if tc.drop {
				f.registry.byPath[f.paths[tc.short]] = []string{kept}
			}
			completeCadenceScans(t, f.svc, f.store)

			proofs := f.proofs(t, pass.ID)
			for _, rootID := range []string{"root-main", "root-extra"} {
				want := !tc.drop || rootID != tc.short
				if proof := proofs[rootID]; proof.ProofDigest == "" || proof.Complete != want {
					t.Errorf("%s stored proof = %+v, want complete %v", rootID, proof, want)
				}
				for _, row := range f.totals(t, pass.ID, rootID) {
					if (row.ScopeComplete == 1) != want || (row.IsSubtotal == 0) != want || row.ProofDigest != proofs[rootID].ProofDigest {
						t.Errorf("%s totals = %+v, want complete %v and the stored digest", rootID, row, want)
					}
				}
			}
			if status := f.gate(t); (status.Status == api.ObligationStatusComplete) == tc.drop {
				t.Errorf("gate = %s (%s) with a scanner missing = %v", status.Status, status.Error, tc.drop)
			}
		})
	}
}

// A pass over an unchanged tree reuses the earlier scan and is answered by it.
func TestPassThatReusesAScanGetsItsOwnProof(t *testing.T) {
	f := newPassFixture(t, map[string][]string{"root-main": {"lycaon-sast"}})
	first := f.request(t, "root-main")
	completeCadenceScans(t, f.svc, f.store)
	second := f.request(t, "root-main")
	completeCadenceScans(t, f.svc, f.store)
	f.svc.Tick(t.Context())

	scans, err := f.store.FullPasses.PassScans(t.Context(), second.ID)
	testutil.FailErr(t, "second pass scans", err)
	if second.ID == first.ID || len(scans) != 1 || scans[0].ID != first.ScanIDs()[0] {
		t.Fatalf("second pass %s scans = %+v, want the scan of %s", second.ID, scans, first.ID)
	}
	if proof := f.proofs(t, second.ID)["root-main"]; !proof.Complete || proof.PassID != second.ID {
		t.Fatalf("second pass proof = %+v, want its own complete proof", proof)
	}
	if status := f.gate(t); status.Status != api.ObligationStatusComplete {
		t.Fatalf("gate = %s (%s), want complete", status.Status, status.Error)
	}
}

// An incomplete proof that a failed write left behind is corrected on retry.
func TestStaleIncompleteProofIsCorrected(t *testing.T) {
	f := newPassFixture(t, map[string][]string{"root-main": {"lycaon-sast"}})
	pass := f.request(t, "root-main")
	testutil.FailErr(t, "store an early incomplete proof", f.store.FullPasses.RecordPassRootProof(t.Context(), scanbase.PassRootProof{
		PassID: pass.ID, RootID: "root-main", Incarnation: "inc-root-main", Operation: "scan_totals_for_pass",
		ResultDigest: "early", InventoryRevision: "early", Audience: scanbase.SessionProofAudience(passSession), ProofDigest: "early",
	}))
	f.svc.ProofPersistHook = func(context.Context, scanbase.PassRootProof) error { return errors.New("database is locked") }
	completeCadenceScans(t, f.svc, f.store)
	if proof := f.proofs(t, pass.ID)["root-main"]; proof.Complete {
		t.Fatalf("proof was stored despite the failed write: %+v", proof)
	}

	f.svc.ProofPersistHook = nil
	f.svc.Tick(t.Context())
	if proof := f.proofs(t, pass.ID)["root-main"]; !proof.Complete || proof.ProofDigest != f.totals(t, pass.ID, "root-main")[0].ProofDigest {
		t.Fatalf("proof after retry = %+v, want the complete answer", proof)
	}
}

package cadence

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDamagedUnrelatedPassDoesNotBlockHealthyGateOrOwedProofs(t *testing.T) {
	f := newTwoFolderFixture(t)
	pass := f.requestAll(t, "wf-a", "sess-a", nil)
	scans := f.claimPassScans(t, pass.ID, 3)

	// Fail storing root-b's proof once so we can also verify OwedPassProofs with a damaged foreign pass.
	droppedRootB := false
	f.svc.ProofPersistHook = func(_ context.Context, proof scanbase.PassRootProof) error {
		if proof.PassID == pass.ID && proof.RootID == "root-b" && !droppedRootB {
			droppedRootB = true
			return errors.New("transient root-b store error")
		}
		return nil
	}
	f.completeScan(t, scans[pairKey{f.pathA, "lycaon-sast"}], api.ScanCoverageComplete)
	f.completeScan(t, scans[pairKey{f.pathB, "lycaon-sast"}], api.ScanCoverageComplete)
	f.completeScan(t, scans[pairKey{f.pathB, "lycaon-secrets"}], api.ScanCoverageComplete)
	f.svc.ProofPersistHook = nil

	// Insert damaged passes of another project: one with a non-object array element,
	// one with a non-array JSON value.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		id, roots string
		order     int64
	}{
		{id: "foreign-non-object", roots: `["not-an-object"]`, order: 900},
		{id: "foreign-non-array", roots: `{"not":"an-array"}`, order: 901},
	} {
		_, err := f.database.ExecContext(t.Context(), `
			INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order)
			VALUES (?, '/foreign/repo', '["lycaon-sast"]', 'manual', ?, ?, ?, ?)
		`, tc.id, now, now, tc.roots, tc.order)
		testutil.FailErr(t, "insert "+tc.id, err)
	}

	// OwedPassProofs must not fail on the damaged foreign passes and must still report pass's owed proof.
	owed, err := f.store.FullPasses.OwedPassProofs(t.Context(), "")
	testutil.FailErr(t, "OwedPassProofs with damaged foreign passes", err)
	if !slices.ContainsFunc(owed, func(o scanbase.OwedPassProof) bool { return o.PassID == pass.ID && o.CanonicalPath == f.pathB }) {
		t.Fatalf("owed proofs = %+v, want owed proof for %s %s", owed, pass.ID, f.pathB)
	}

	// ListPassesForProject / ListPassesForScope for proj-two must succeed despite damaged foreign passes.
	projPasses, err := f.store.FullPasses.ListPassesForProject(t.Context(), "proj-two")
	testutil.FailErr(t, "ListPassesForProject with damaged foreign passes", err)
	if len(projPasses) != 1 || projPasses[0].PassID != pass.ID {
		t.Fatalf("ListPassesForProject = %+v, want [%s]", projPasses, pass.ID)
	}

	// Reconcile owed proofs and verify the workflow gate succeeds despite damaged foreign passes.
	f.svc.Tick(t.Context())
	got := f.gateStatus(t, "wf-a", "sess-a", "complete")
	if got.Status != api.ObligationStatusComplete {
		t.Fatalf("healthy workflow gate with damaged foreign pass = %q (err=%q), want complete", got.Status, got.Error)
	}
}

func TestUnnamedBaselineChoosesAmongCallerVisibleScans(t *testing.T) {
	f := newMultiRootFixture(t)

	// Scan A1: proj-1 on shared folder.
	passA1 := f.requestProjectOne(t, "wf-p1-a", "sess-a")
	app1, sharedA1 := f.claimBothRoots(t, passA1.ID)
	f.settle(t, app1, "sast.a1.app", "main.go", 1)
	f.settle(t, sharedA1, "sast.a1.shared", "main.go", 2)

	// Scan B1: proj-2 on the same shared folder after a source change.
	f.clock.Advance(time.Minute)
	testutil.FailErr(t, "change shared for B1", os.WriteFile(filepath.Join(f.dirShared, "b1.go"), []byte("package main\nfunc b1() {}\n"), 0o644))
	passB1 := f.requestProjectTwo(t)
	sharedB1 := f.claim(t, passB1.ID)
	f.settle(t, sharedB1, "sast.b1.shared", "b1.go", 2)

	// Scan A2: proj-1 on the same shared folder after another source change.
	f.clock.Advance(time.Minute)
	testutil.FailErr(t, "change shared for A2", os.WriteFile(filepath.Join(f.dirShared, "a2.go"), []byte("package main\nfunc a2() {}\n"), 0o644))
	testutil.FailErr(t, "change app for A2", os.WriteFile(filepath.Join(f.dirApp, "a2.go"), []byte("package main\nfunc a2App() {}\n"), 0o644))
	passA2 := f.requestProjectOne(t, "wf-p1-a", "sess-a")
	app2, sharedA2 := f.claimBothRoots(t, passA2.ID)
	f.settle(t, app2, "sast.a2.app", "a2.go", 1)
	f.settle(t, sharedA2, "sast.a2.shared", "a2.go", 2)

	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}).BindRoot(readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-1",
		RootID:          "root-p1-shared",
		RootIncarnation: "p1-v1",
		CanonicalPath:   f.pathShared,
		Audience:        scanbase.SessionProofAudience("sess-a"),
	}, "sess-a")

	// Unnamed baseline must choose proj-1's own earlier scan A1, not proj-2's B1.
	rows, _, err := readers.ScanComparison(t.Context(), recordrelations.Request{
		Equal: map[string]any{"new_scan_id": sharedA2.ID},
	})
	testutil.FailErr(t, "ScanComparison unnamed baseline", err)
	if len(rows) == 0 {
		t.Fatal("ScanComparison returned no rows")
	}
	if rows[0].BaselineScanId != sharedA1.ID {
		t.Fatalf("unnamed baseline = %q, want proj-1 scan %q (not proj-2 scan %q)", rows[0].BaselineScanId, sharedA1.ID, sharedB1.ID)
	}

	// Explicitly naming proj-2's scan B1 as baseline must still be refused.
	_, _, err = readers.ScanComparison(t.Context(), recordrelations.Request{
		Equal: map[string]any{"new_scan_id": sharedA2.ID, "old_scan_id": sharedB1.ID},
	})
	var reject *scanbase.CompareReject
	if !errors.As(err, &reject) || reject.Code != policycode.ScanCompareProjectMismatch {
		t.Fatalf("named foreign baseline err = %v, want CompareReject(%s)", err, policycode.ScanCompareProjectMismatch)
	}
}

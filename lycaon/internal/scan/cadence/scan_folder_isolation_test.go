package cadence

import (
	"context"
	"errors"
	"fmt"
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

	// ListPassesWithScansForProject / ListPassesForScope for proj-two must succeed despite damaged foreign passes.
	projPasses, err := f.store.FullPasses.ListPassesWithScansForProject(t.Context(), "proj-two", scanbase.PassStatusOptions{})
	testutil.FailErr(t, "ListPassesWithScansForProject with damaged foreign passes", err)
	if len(projPasses) != 1 || projPasses[0].Pass.PassID != pass.ID {
		t.Fatalf("ListPassesWithScansForProject = %+v, want [%s]", projPasses, pass.ID)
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

func TestUnnamedBaselineBeyondLimitEqualTimestampsAndVisibilityError(t *testing.T) {
	t.Run("beyond_500_limit", func(t *testing.T) {
		f := newMultiRootFixture(t)
		passA1 := f.requestProjectOne(t, "wf-p1-a", "sess-a")
		app1, sharedA1 := f.claimBothRoots(t, passA1.ID)
		f.settle(t, app1, "sast.a1.app", "main.go", 1)
		f.settle(t, sharedA1, "sast.a1.shared", "main.go", 2)

		// Insert 510 intervening foreign scans on the shared folder so A1 lies beyond the 500-scan page limit.
		tx, err := f.database.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin tx", err)
		baseTime := f.clock.Now().Add(time.Second)
		for i := 1; i <= 510; i++ {
			ts := baseTime.Add(time.Duration(i) * time.Millisecond).UTC().Format(time.RFC3339Nano)
			scanID := fmt.Sprintf("foreign-scan-%04d", i)
			passID := fmt.Sprintf("foreign-pass-%04d", i)
			rootsJSON := fmt.Sprintf(`[{"root_id":"root-p2-shared","incarnation":"p2-v1","project_id":"proj-2","canonical_path":%q,"scanners":["lycaon-sast"]}]`, f.pathShared)
			_, err = tx.ExecContext(t.Context(), `
				INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order)
				VALUES (?, ?, '["lycaon-sast"]', 'manual', ?, ?, ?, ?)
			`, passID, f.pathShared, ts, ts, rootsJSON, 100+i)
			testutil.FailErr(t, "insert foreign pass", err)
			_, err = tx.ExecContext(t.Context(), `
				INSERT INTO security_assessments (id, canonical_path, source_snapshot_id, required_scanners_json, is_complete, target_kind, trigger, created_at)
				VALUES (?, ?, 'snap-f', '["lycaon-sast"]', 1, 'full', 'manual', ?)
			`, passID, f.pathShared, ts)
			testutil.FailErr(t, "insert foreign assessment", err)
			_, err = tx.ExecContext(t.Context(), `
				INSERT INTO code_scans (id, canonical_path, categories_json, scanner_id, status, created_at, completed_at, source_snapshot_id, reuse_key)
				VALUES (?, ?, '["sast"]', 'lycaon-sast', 'complete', ?, ?, 'snap-f', ?)
			`, scanID, f.pathShared, ts, ts, scanID)
			testutil.FailErr(t, "insert foreign scan", err)
			_, err = tx.ExecContext(t.Context(), `
				INSERT INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)
			`, passID, scanID, ts)
			testutil.FailErr(t, "bind foreign scan", err)
			_, err = tx.ExecContext(t.Context(), `
				INSERT INTO scan_run_facts (scan_id, assessment_id, target_kind, execution_manifest_json, execution_fingerprint, fingerprint_scheme, coverage_status, finding_set_id)
				VALUES (?, ?, 'full', '{}', 'exec-f', 'security-finding-v1', 'complete', '')
			`, scanID, passID)
			testutil.FailErr(t, "insert foreign scan facts", err)
		}
		testutil.FailErr(t, "commit foreign scans", tx.Commit())

		// New proj-1 scan A2 after all 510 intervening foreign scans.
		f.clock.Advance(10 * time.Minute)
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

		rows, _, err := readers.ScanComparison(t.Context(), recordrelations.Request{
			Equal: map[string]any{"new_scan_id": sharedA2.ID},
		})
		testutil.FailErr(t, "ScanComparison beyond 500 scans", err)
		if len(rows) == 0 || rows[0].BaselineScanId != sharedA1.ID {
			t.Fatalf("baseline beyond 500 scans = %+v, want %q", rows, sharedA1.ID)
		}
	})

	t.Run("equal_timestamps_and_visibility_error", func(t *testing.T) {
		f := newMultiRootFixture(t)
		passA1 := f.requestProjectOne(t, "wf-p1-a", "sess-a")
		app1, sharedA1 := f.claimBothRoots(t, passA1.ID)
		f.settle(t, app1, "sast.a1.app", "main.go", 1)
		f.settle(t, sharedA1, "sast.a1.shared", "main.go", 2)

		testutil.FailErr(t, "change shared for A2", os.WriteFile(filepath.Join(f.dirShared, "a2.go"), []byte("package main\nfunc a2() {}\n"), 0o644))
		testutil.FailErr(t, "change app for A2", os.WriteFile(filepath.Join(f.dirApp, "a2.go"), []byte("package main\nfunc a2App() {}\n"), 0o644))
		passA2 := f.requestProjectOne(t, "wf-p1-a", "sess-a")
		app2, sharedA2 := f.claimBothRoots(t, passA2.ID)
		f.settle(t, app2, "sast.a2.app", "a2.go", 1)
		f.settle(t, sharedA2, "sast.a2.shared", "a2.go", 2)

		// Force both scans to have the exact same created_at timestamp.
		sameTS := "2026-12-26T12:00:00Z"
		_, err := f.database.ExecContext(t.Context(), `UPDATE code_scans SET created_at = ? WHERE id IN (?, ?)`, sameTS, sharedA1.ID, sharedA2.ID)
		testutil.FailErr(t, "set equal created_at", err)

		readers := &recordrelations.Readers{}
		(&scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}).BindRoot(readers, scanrecords.RootScope{
			Readable:        allPaths,
			ProjectID:       "proj-1",
			RootID:          "root-p1-shared",
			RootIncarnation: "p1-v1",
			CanonicalPath:   f.pathShared,
			Audience:        scanbase.SessionProofAudience("sess-a"),
		}, "sess-a")

		// A2 (higher rowid) picks A1 as its earlier scan.
		rows, _, err := readers.ScanComparison(t.Context(), recordrelations.Request{
			Equal: map[string]any{"new_scan_id": sharedA2.ID},
		})
		testutil.FailErr(t, "ScanComparison equal ts A2", err)
		if len(rows) == 0 || rows[0].BaselineScanId != sharedA1.ID {
			t.Fatalf("equal-timestamp A2 baseline = %+v, want %q", rows, sharedA1.ID)
		}

		// A1 (lower rowid) must NOT pick A2 even though they share the exact same timestamp.
		_, _, err = readers.ScanComparison(t.Context(), recordrelations.Request{
			Equal: map[string]any{"new_scan_id": sharedA1.ID},
		})
		var reject *scanbase.CompareReject
		if !errors.As(err, &reject) || reject.Code != policycode.ScanCompareOldNotFound {
			t.Fatalf("equal-timestamp A1 err = %v, want CompareReject(%s)", err, policycode.ScanCompareOldNotFound)
		}

		// An error from the visibility predicate ends the search instead of skipping the candidate.
		lookupErr := errors.New("visibility check failed")
		a2Rec, err := f.store.Reads.Get(t.Context(), sharedA2.ID)
		testutil.FailErr(t, "Get A2", err)
		_, err = f.store.Reads.PreviousComplete(t.Context(), *a2Rec, func(context.Context, api.CodeScan) (bool, error) {
			return false, lookupErr
		})
		if !errors.Is(err, lookupErr) {
			t.Fatalf("PreviousComplete visibility error = %v, want %v", err, lookupErr)
		}
	})
}

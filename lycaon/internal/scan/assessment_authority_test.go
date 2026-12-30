package scan

import (
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAssessmentAuthorityRequiresDeclaredCoverage(t *testing.T) {
	for _, coverage := range []api.ScanCoverageStatus{
		"", api.ScanCoveragePartial, api.ScanCoverageUnavailable,
		api.ScanCoverageBounded, api.ScanCoverageComplete,
	} {
		name := string(coverage)
		if name == "" {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			store := authorityTestStore(t)
			record := authorityScan("scan", "assessment", t.TempDir(), "snapshot", "sast", api.ScanTargetFull, nil)
			record.Status = api.CodeScanStatusComplete
			record.CoverageStatus = coverage
			record.ExecutionManifest.DefinitionFingerprint = ""
			testutil.FailErr(t, "insert completed scan", store.Runs.Insert(t.Context(), record, nil, ""))
			wantAuthority := coverage == api.ScanCoverageComplete || coverage == api.ScanCoverageBounded
			if got := EstablishesAuthority(record); got != wantAuthority {
				t.Fatalf("scan authority = %t, want %t", got, wantAuthority)
			}
			var complete bool
			err := store.DB().QueryRowContext(t.Context(),
				"SELECT is_complete FROM security_assessments WHERE id = ?", record.AssessmentID).Scan(&complete)
			testutil.FailErr(t, "read persisted authority", err)
			if complete != wantAuthority {
				t.Fatalf("persisted authority = %t, want %t", complete, wantAuthority)
			}
			view, err := store.Findings.AssessmentView(t.Context(), []string{record.CanonicalPath})
			testutil.FailErr(t, "read assessment authority", err)
			if (view.CurrentID != "") != wantAuthority {
				t.Fatalf("current assessment = %q, want authority %t", view.CurrentID, wantAuthority)
			}
			summary := BuildAssessmentSummary(record.AssessmentID, []api.CodeScan{record})
			if summary.CoverageStatus != coverage {
				t.Fatalf("summary coverage = %q, want %q", summary.CoverageStatus, coverage)
			}
		})
	}
}

func TestAssessmentSummaryDoesNotFillMissingMemberCoverage(t *testing.T) {
	summary := BuildAssessmentSummary("assessment", []api.CodeScan{
		{ScannerID: "sast", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete},
		{ScannerID: "secrets", Status: api.CodeScanStatusComplete},
	})
	if summary.CoverageStatus != "" {
		t.Fatalf("coverage = %q, want missing member coverage to remain unknown", summary.CoverageStatus)
	}
}

func TestAssessmentRecencyBreaksTimestampTiesByAdmission(t *testing.T) {
	for _, multipleRoots := range []bool{false, true} {
		name := "one root"
		if multipleRoots {
			name = "multiple roots"
		}
		t.Run(name, func(t *testing.T) {
			store := authorityTestStore(t)
			root := t.TempDir()
			paths := []string{root}
			at := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
			ids := []string{"z-oldest", "m-middle", "a-newest"}
			for i, id := range ids {
				if multipleRoots && i > 0 {
					root = t.TempDir()
					paths = append(paths, root)
				}
				record := authorityScan("scan-"+id, id, root, "snapshot-"+id, "sast", api.ScanTargetFull, nil)
				record.CreatedAt = at
				testutil.FailErr(t, "insert assessment "+id, store.Runs.Insert(t.Context(), record, nil, ""))
				completeNextScan(t, store, findingstest.Finding(id, api.FindingLevelHigh, id, "main.go", 1))
			}
			view, err := store.Findings.AssessmentView(t.Context(), paths)
			testutil.FailErr(t, "read tied assessments", err)
			if view.LatestAttemptID != ids[2] || view.CurrentID != ids[2] || view.PreviousID != ids[1] {
				t.Fatalf("assessment order = latest %s, current %s, previous %s", view.LatestAttemptID, view.CurrentID, view.PreviousID)
			}
			if !multipleRoots {
				comparison, err := (&CoordinatorImpl{reads: store.Reads, runs: store.Runs, findings: store.Findings}).BoardComparison(t.Context(), view.Previous[0], view.Current[0])
				testutil.FailErr(t, "read forward comparison", err)
				if comparison.NewCount != 1 || comparison.ResolvedCount != 1 {
					t.Fatalf("comparison = %+v, want the newest transition", comparison)
				}
			}
		})
	}
}

func TestAssessmentPriorityPreservesWorkAndIncompleteResults(t *testing.T) {
	all := api.AllCodeScanStatusValues()
	for _, a := range all {
		for _, b := range all {
			statuses := map[api.CodeScanStatus]bool{a: true, b: true, "future": true}
			got := aggregateAssessmentStatus(statuses)
			if got != a && got != b {
				t.Fatalf("invented status %q for %v", got, statuses)
			}
			if got.IsActive() != (a.IsActive() || b.IsActive()) ||
				(got == api.CodeScanStatusComplete) != (a == api.CodeScanStatusComplete && b == api.CodeScanStatusComplete) ||
				(got == api.CodeScanStatusRunning) != (a == api.CodeScanStatusRunning || b == api.CodeScanStatusRunning) {
				t.Fatalf("assessment %q misrepresents %v", got, statuses)
			}
		}
	}
}

func TestBoardComparisonSkipsForeignFolderPassBetweenSameRootPasses(t *testing.T) {
	store := authorityTestStore(t)
	ctx := t.Context()
	rootA := t.TempDir()
	rootB := t.TempDir()
	at := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)

	r1 := authorityScan("scan-a1", "pass-a1", rootA, "snap-a1", "sast", api.ScanTargetFull, nil)
	r1.CreatedAt = at
	testutil.FailErr(t, "insert a1", store.Runs.Insert(ctx, r1, nil, ""))
	completeNextScan(t, store, findingstest.Finding("f1", api.FindingLevelHigh, "r1", "a.go", 1))

	// The same scanner ran on A, but the pass also covered a folder outside the project.
	testutil.FailErr(t, "insert joint pass", store.FullPasses.InsertFullPass(ctx, FullPassDraft{
		ID: "pass-mid", CanonicalPath: rootA, Scanners: []string{"sast"},
		Trigger: api.ScanTriggerManual, RequestedAt: at.Add(time.Minute),
		RequiredRoots: []RequiredRoot{
			{RootID: "a", CanonicalPath: rootA, Scanners: []string{"sast"}},
			{RootID: "b", CanonicalPath: rootB, Scanners: []string{}},
		},
	}))
	testutil.FailErr(t, "start joint pass", store.FullPasses.MarkFullPassStarted(ctx, "pass-mid", at.Add(time.Minute)))
	rMid := authorityScan("scan-mid", "pass-mid", rootA, "snap-mid", "sast", api.ScanTargetFull, nil)
	rMid.CreatedAt = at.Add(time.Minute)
	testutil.FailErr(t, "insert mid", store.Runs.Insert(ctx, rMid, nil, ""))
	completeNextScan(t, store)
	joint, err := store.Findings.AssessmentView(ctx, []string{rootA, rootB})
	testutil.FailErr(t, "read joint view", err)
	if joint.CurrentID != "pass-mid" {
		t.Fatalf("joint view current = %q, want pass-mid", joint.CurrentID)
	}

	r2 := authorityScan("scan-a2", "pass-a2", rootA, "snap-a2", "sast", api.ScanTargetFull, nil)
	r2.CreatedAt = at.Add(3 * time.Minute)
	testutil.FailErr(t, "insert a2", store.Runs.Insert(ctx, r2, nil, ""))
	completeNextScan(t, store, findingstest.Finding("f2", api.FindingLevelHigh, "r2", "a.go", 2))

	view, err := store.Findings.AssessmentView(ctx, []string{rootA})
	testutil.FailErr(t, "read single-folder view", err)
	if view.CurrentID != "pass-a2" || view.PreviousID != "pass-a1" {
		t.Fatalf("single-folder pair = %s, %s", view.CurrentID, view.PreviousID)
	}
	comp, err := (&CoordinatorImpl{reads: store.Reads}).BoardComparison(ctx, view.Previous[0], view.Current[0])
	testutil.FailErr(t, "read forward comparison across intermediate non-matching pass", err)
	if comp.NewCount != 1 || comp.ResolvedCount != 1 {
		t.Fatalf("comparison = %+v, want new=1 resolved=1", comp)
	}
}

func TestCorruptPassRootsDoNotBlockAssessmentViewOrFullPassesForPath(t *testing.T) {
	store := authorityTestStore(t)
	ctx := t.Context()
	root := t.TempDir()
	at := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)

	good := authorityScan("scan-good", "pass-good", root, "snap-1", "sast", api.ScanTargetFull, nil)
	good.CreatedAt = at
	testutil.FailErr(t, "insert good", store.Runs.Insert(ctx, good, nil, ""))
	completeNextScan(t, store)

	// Insert a newer full pass with corrupt required_roots_json (missing scanners field) and a bound scan.
	corrupt := authorityScan("scan-corrupt", "pass-corrupt", root, "snap-2", "sast", api.ScanTargetFull, nil)
	corrupt.CreatedAt = at.Add(time.Minute)
	testutil.FailErr(t, "insert corrupt scan", store.Runs.Insert(ctx, corrupt, nil, ""))
	completeNextScan(t, store)
	testutil.FailErr(t, "insert full pass", store.FullPasses.InsertFullPass(ctx, FullPassDraft{
		ID: "pass-corrupt", CanonicalPath: root, Scanners: []string{"sast"},
		Trigger: api.ScanTriggerManual, RequestedAt: at.Add(time.Minute),
	}))
	_, err := store.DB().ExecContext(ctx, `
		UPDATE security_full_passes SET required_roots_json = ? WHERE id = 'pass-corrupt'
	`, `[{"root_id":"r1","incarnation":"i1","canonical_path":"`+root+`"}]`)
	testutil.FailErr(t, "corrupt required_roots_json", err)
	view, err := store.Findings.AssessmentView(ctx, []string{root})
	testutil.FailErr(t, "AssessmentView skips corrupt pass", err)
	if view.LatestAttemptID != "pass-good" || view.CurrentID != "pass-good" {
		t.Fatalf("AssessmentView = latest:%q current:%q, want pass-good", view.LatestAttemptID, view.CurrentID)
	}

	passes, err := store.FullPasses.FullPassesForPath(ctx, root)
	testutil.FailErr(t, "FullPassesForPath skips corrupt pass", err)
	for _, p := range passes {
		if p.ID == "pass-corrupt" {
			t.Fatalf("corrupt pass should have been skipped in FullPassesForPath")
		}
	}
}

package scan

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func authorityTestStore(t *testing.T) *SQLStore {
	t.Helper()
	database := testdbfixture.Open(t, "store.DB()")
	return NewSQLStore(database)
}

func authorityScan(id, assessmentID, root, snapshot, scanner string, target api.ScanTargetKind, deleted []string) api.CodeScan {
	return api.CodeScan{
		ID: id, AssessmentID: assessmentID, CanonicalPath: root,
		SourceSnapshotID: snapshot, ScannerID: scanner,
		Categories: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
		Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
		TargetKind: target, DeletedPaths: append([]string(nil), deleted...),
		ScanExecutionEvidence: api.ScanExecutionEvidence{
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64),
			FingerprintScheme:    api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact",
			SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
		},
		CreatedAt: time.Now().UTC(),
	}
}

func completeNextScan(t *testing.T, store *SQLStore, findings ...api.SecurityFinding) api.CodeScan {
	t.Helper()
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "ClaimNext", err)
	won, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings})
	testutil.FailErr(t, "MarkComplete", err)
	if !won {
		t.Fatalf("scan %s lost completion claim", claimed.ID)
	}
	completed, err := store.Reads.Get(t.Context(), claimed.ID)
	testutil.FailErr(t, "Get completed", err)
	return *completed
}

func TestIncrementalFindingSetCarriesUntouchedAndAppliesDeletion(t *testing.T) {
	store := authorityTestStore(t)
	root := t.TempDir()
	baseline := authorityScan("scan-base", "assessment-base", root, "snapshot-1", "sast", api.ScanTargetFull, nil)
	testutil.FailErr(t, "insert baseline", store.Runs.Insert(t.Context(), baseline, nil, ""))
	a1 := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	b1 := findingstest.Finding("rule-b", api.FindingLevelMedium, "b", "b.go", 1)
	completeNextScan(t, store, a1, b1)

	changed := authorityScan("scan-change", "assessment-change", root, "snapshot-2", "sast", api.ScanTargetPaths, nil)
	testutil.FailErr(t, "insert incremental", store.Runs.Insert(t.Context(), changed, []string{"a.go"}, "snapshot-1"))
	a2 := findingstest.Finding("rule-a-new", api.FindingLevelCritical, "a2", "a.go", 2)
	afterChange := completeNextScan(t, store, a2)
	if afterChange.CoverageStatus != api.ScanCoverageComplete || len(afterChange.Findings) != 2 {
		t.Fatalf("incremental finding set = coverage %q findings %#v", afterChange.CoverageStatus, afterChange.Findings)
	}
	if scanfindings.PrimaryURI(afterChange.Findings[0]) == scanfindings.PrimaryURI(afterChange.Findings[1]) {
		t.Fatalf("untouched b.go finding was not carried forward: %#v", afterChange.Findings)
	}

	deleted := authorityScan("scan-delete", "assessment-delete", root, "snapshot-3", "sast", api.ScanTargetPaths, []string{"b.go"})
	testutil.FailErr(t, "insert deletion", store.Runs.Insert(t.Context(), deleted, nil, "snapshot-2"))
	afterDelete := completeNextScan(t, store)
	if afterDelete.CoverageStatus != api.ScanCoverageComplete || len(afterDelete.Findings) != 1 || scanfindings.PrimaryURI(afterDelete.Findings[0]) != "a.go" {
		t.Fatalf("deletion reduction = coverage %q findings %#v", afterDelete.CoverageStatus, afterDelete.Findings)
	}
}

func TestIncrementalFindingSetWithoutCompatibleBaseIsPartial(t *testing.T) {
	store := authorityTestStore(t)
	scan := authorityScan("scan-partial", "assessment-partial", t.TempDir(), "snapshot-1", "sast", api.ScanTargetPaths, nil)
	testutil.FailErr(t, "insert path scan", store.Runs.Insert(t.Context(), scan, []string{"a.go"}, ""))
	completed := completeNextScan(t, store)
	if completed.CoverageStatus != api.ScanCoveragePartial || completed.FindingSetID == "" {
		t.Fatalf("coverage = %q finding_set_id=%q", completed.CoverageStatus, completed.FindingSetID)
	}
}

func TestBoundedAdmissionReportsBoundedCoverageAndStillBasesIncrements(t *testing.T) {
	store := authorityTestStore(t)
	root := t.TempDir()
	scan := authorityScan("scan-bounded", "assessment-bounded", root, "snapshot-1", "sast", api.ScanTargetFull, nil)
	scan.SourceAdmissionMode = string(sourcesnapshot.AdmissionScopeBounded)
	testutil.FailErr(t, "insert bounded scan", store.Runs.Insert(t.Context(), scan, nil, ""))
	a1 := findingstest.Finding("rule-a", api.FindingLevelHigh, "a1", "a.go", 1)
	b1 := findingstest.Finding("rule-b", api.FindingLevelHigh, "b1", "b.go", 1)
	completed := completeNextScan(t, store, a1, b1)
	if completed.CoverageStatus != api.ScanCoverageBounded {
		t.Fatalf("bounded admission coverage = %q, want bounded: the engine read every admitted file", completed.CoverageStatus)
	}

	changed := authorityScan("scan-bounded-delta", "assessment-bounded-delta", root, "snapshot-2", "sast", api.ScanTargetPaths, nil)
	changed.SourceAdmissionMode = string(sourcesnapshot.AdmissionScopeBounded)
	testutil.FailErr(t, "insert bounded delta", store.Runs.Insert(t.Context(), changed, []string{"a.go"}, "snapshot-1"))
	a2 := findingstest.Finding("rule-a-new", api.FindingLevelCritical, "a2", "a.go", 2)
	afterChange := completeNextScan(t, store, a2)
	if afterChange.CoverageStatus != api.ScanCoverageBounded || len(afterChange.Findings) != 2 {
		t.Fatalf("bounded delta = coverage %q findings %#v; the bounded run must serve as its base", afterChange.CoverageStatus, afterChange.Findings)
	}
}

func TestAssessmentViewKeepsCurrentWhenLatestAttemptFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := authorityTestStore(t)
		root := t.TempDir()
		insertAssessment := func(id, snapshot string) {
			t.Helper()
			_, err := store.Runs.EnsureAssessment(t.Context(), AssessmentDraft{
				ID: id, CanonicalPath: root, SourceSnapshotID: snapshot,
				RequiredScanners: []string{"sast", "secrets"},
				Target:           TargetSelection{Kind: api.ScanTargetFull}, Trigger: api.ScanTriggerManual,
			})
			testutil.FailErr(t, "ensureAssessment", err)
			for _, scannerID := range []string{"sast", "secrets"} {
				scan := authorityScan(id+"-"+scannerID, id, root, snapshot, scannerID, api.ScanTargetFull, nil)
				testutil.FailErr(t, "insert assessment member", store.Runs.Insert(t.Context(), scan, nil, ""))
			}
		}

		insertAssessment("assessment-good", "snapshot-1")
		completeNextScan(t, store)
		completeNextScan(t, store)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		insertAssessment("assessment-bad", "snapshot-2")
		failed, err := store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim failed member", err)
		won, err := store.Runs.FinalizeFailure(t.Context(), failed, api.CodeScanStatusFailed, "SCAN_ENGINE_FAILED", "engine failed")
		testutil.FailErr(t, "FinalizeFailure", err)
		if !won {
			t.Fatal("failed member lost claim")
		}
		completeNextScan(t, store)

		view, err := store.Findings.AssessmentView(t.Context(), []string{root})
		testutil.FailErr(t, "AssessmentView", err)
		if view.CurrentID != "assessment-good" || view.LatestAttemptID != "assessment-bad" {
			t.Fatalf("assessment view = %+v", view)
		}
		latest := BuildAssessmentSummary(view.LatestAttemptID, view.LatestAttempt)
		if latest == nil || latest.Status != api.CodeScanStatusFailed || latest.CoverageStatus != api.ScanCoverageUnavailable {
			t.Fatalf("latest attempt summary = %+v", latest)
		}
	})
}

func TestCompareRejectsIncompatibleAuthorities(t *testing.T) {
	root := t.TempDir()
	cases := []struct {
		name      string
		mutateOld func(*api.CodeScan)
		mutateNew func(*api.CodeScan)
		wantCode  string
	}{
		{
			name: "scanner", wantCode: policycode.ScanCompareScannerMismatch.String(),
			mutateNew: func(scan *api.CodeScan) {
				scan.ScannerID = "secrets"
				scan.ExecutionManifest.ScannerID = "secrets"
			},
		},
		{
			name: "fingerprint scheme", wantCode: policycode.ScanCompareFingerprintSchemeMismatch.String(),
			mutateNew: func(scan *api.CodeScan) {
				scan.FingerprintScheme = "other-scheme"
				scan.ExecutionManifest.FingerprintScheme = "other-scheme"
			},
		},
		{
			name: "definition", wantCode: policycode.ScanCompareDefinitionMismatch.String(),
			mutateNew: func(scan *api.CodeScan) {
				scan.ExecutionFingerprint = strings.Repeat("c", 64)
			},
		},
		{
			name: "coverage", wantCode: policycode.ScanCompareCoverageIncomplete.String(),
			mutateNew: func(scan *api.CodeScan) {
				scan.SourceCaptureQuality = "observed"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := authorityTestStore(t)
			oldScan := authorityScan("old", "assessment-old", root, "snapshot-old", "sast", api.ScanTargetFull, nil)
			newScan := authorityScan("new", "assessment-new", root, "snapshot-new", "sast", api.ScanTargetFull, nil)
			if tc.mutateOld != nil {
				tc.mutateOld(&oldScan)
			}
			if tc.mutateNew != nil {
				tc.mutateNew(&newScan)
			}
			testutil.FailErr(t, "insert old", store.Runs.Insert(t.Context(), oldScan, nil, ""))
			completeNextScan(t, store)
			testutil.FailErr(t, "insert new", store.Runs.Insert(t.Context(), newScan, nil, ""))
			completeNextScan(t, store)

			_, err := (&CoordinatorImpl{reads: store.Reads, runs: store.Runs, findings: store.Findings}).Compare(t.Context(), oldScan.ID, newScan.ID)
			var reject *CompareReject
			if !errors.As(err, &reject) || reject.Code.String() != tc.wantCode {
				t.Fatalf("compare error = %v, want %s", err, tc.wantCode)
			}
		})
	}
}

// TestCompareAndQueryRefuseMissingOrIncompleteScans reads one complete and one
// pending scan through compare, baseline resolution and query, checking the
// code each refusal carries.
func TestCompareAndQueryRefuseMissingOrIncompleteScans(t *testing.T) {
	root := t.TempDir()
	store := authorityTestStore(t)
	testutil.FailErr(t, "insert complete", store.Runs.Insert(t.Context(), authorityScan("done", "assessment-done", root, "snapshot-done", "sast", api.ScanTargetFull, nil), nil, ""))
	completeNextScan(t, store)
	testutil.FailErr(t, "insert pending", store.Runs.Insert(t.Context(), authorityScan("pending", "assessment-pending", root, "snapshot-pending", "sast", api.ScanTargetFull, nil), nil, ""))
	coord := &CoordinatorImpl{reads: store.Reads, runs: store.Runs, findings: store.Findings}

	for _, tc := range []struct {
		name                string
		call                func() error
		want                policycode.Code
		wantBaselineMissing bool
	}{
		{"compare unknown old", func() error { _, err := coord.Compare(t.Context(), "absent", "done"); return err }, policycode.ScanCompareOldNotFound, false},
		{"compare unknown new", func() error { _, err := coord.Compare(t.Context(), "done", "absent"); return err }, policycode.ScanCompareNewNotFound, false},
		{"compare pending", func() error { _, err := coord.Compare(t.Context(), "done", "pending"); return err }, policycode.ScanCompareNotComplete, false},
		{"baseline of unknown scan", func() error { _, err := ResolveCompareBaseline(t.Context(), coord, "", "absent", nil); return err }, policycode.ScanCompareNewNotFound, false},
		{"baseline of first scan", func() error { _, err := ResolveCompareBaseline(t.Context(), coord, "", "done", nil); return err }, policycode.ScanCompareOldNotFound, true},
		{"query pending", func() error { _, err := coord.Query(t.Context(), QueryRequest{ScanID: "pending"}); return err }, policycode.ScanNotComplete, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			var compare *CompareReject
			var drilldown *DrilldownReject
			var got policycode.Code
			switch {
			case errors.As(err, &compare):
				got = compare.Code
			case errors.As(err, &drilldown):
				got = drilldown.Code
			}
			if got != tc.want || err.Error() != tc.want.String() {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if tc.wantBaselineMissing {
				if compare == nil || compare.Data["scan_baseline_missing"] != true {
					t.Fatalf("compare.Data = %+v, want scan_baseline_missing=true", compare.Data)
				}
			} else if compare != nil {
				if _, ok := compare.Data["scan_baseline_missing"]; ok {
					t.Fatalf("compare.Data = %+v, want scan_baseline_missing absent", compare.Data)
				}
			}
		})
	}
}

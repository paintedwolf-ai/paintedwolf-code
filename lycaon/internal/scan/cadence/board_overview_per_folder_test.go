package cadence

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/scan/toolapi"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func readPassReceipt(t *testing.T, store *scanbase.SQLStore, passID string) toolapi.ScanPackToolResult {
	t.Helper()
	pass, err := store.FullPasses.FullPass(t.Context(), passID)
	testutil.FailErr(t, "FullPass "+passID, err)
	if pass == nil {
		t.Fatalf("FullPass %s not found", passID)
	}
	raw, err := (toolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}).FullPassReceipt(t.Context(), *pass, toolapi.ReceiptOptions{})
	testutil.FailErr(t, "FullPassReceipt "+passID, err)
	var out toolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal FullPassReceipt", json.Unmarshal([]byte(raw), &out))
	return out
}

func assessmentIsComplete(t *testing.T, store *scanbase.SQLStore, assessmentID string) bool {
	t.Helper()
	var done bool
	err := store.DB().QueryRowContext(t.Context(),
		"SELECT is_complete FROM security_assessments WHERE id = ?", assessmentID).Scan(&done)
	testutil.FailErr(t, "read is_complete for "+assessmentID, err)
	return done
}

func scannerStateByID(t *testing.T, overview api.SecurityOverview, scannerID string) api.SecurityScannerState {
	t.Helper()
	for _, s := range overview.Scanners {
		if s.ID == scannerID {
			return s
		}
	}
	t.Fatalf("scanner %s not found in overview: %+v", scannerID, overview.Scanners)
	return api.SecurityScannerState{}
}

func claimBusyScanner(t *testing.T, f *passFixture, rootKey, scannerID string) *api.CodeScan {
	t.Helper()
	busy := authorityScan("busy-"+rootKey+"-"+scannerID, "busy-"+rootKey+"-"+scannerID, f.paths[rootKey], "busy-snapshot", scannerID, api.ScanTargetPaths, nil)
	busy.Trigger = api.ScanTriggerWriteBurst
	testutil.FailErr(t, "occupy "+scannerID, f.store.Runs.Insert(t.Context(), busy, []string{"main.go"}, ""))
	claimed, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim busy "+busy.ID, err)
	if claimed.ID != busy.ID {
		t.Fatalf("claimed %s, want busy %s", claimed.ID, busy.ID)
	}
	return claimed
}

func releaseBusyScanner(t *testing.T, f *passFixture, busy *api.CodeScan) {
	t.Helper()
	won, err := f.store.Runs.MarkComplete(t.Context(), busy, &scanoutput.Result{})
	testutil.FailErr(t, "complete busy "+busy.ID, err)
	if !won {
		t.Fatalf("busy scan %s lost claim", busy.ID)
	}
	done, err := f.store.Reads.Get(t.Context(), busy.ID)
	testutil.FailErr(t, "get busy "+busy.ID, err)
	f.svc.OnTerminal(t.Context(), *done)
	f.svc.Tick(t.Context())
}

func TestTwoFolderPassBoardOverviewReceiptAndRecordsAgree(t *testing.T) {
	t.Run("b_finishes_while_a_waiting_then_a_finishes", testTwoFolderBFinishesWhileAWaiting)
	t.Run("a_finishes_while_b_waiting_then_b_finishes", testTwoFolderAFinishesWhileBWaiting)
	t.Run("one_folder_failed", testTwoFolderOneFailed)
	t.Run("one_folder_without_scanner", testTwoFolderOneWithoutScanner)
	t.Run("two_complete_passes_compare_by_folder_and_scanner", testTwoFolderCompareByFolderAndScanner)
}

func testTwoFolderBFinishesWhileAWaiting(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})
	busyA := claimBusyScanner(t, f, "root-a", sast)
	pass, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull", err)

	// Complete B's scan while A is still occupied by busyA.
	claimedB, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim B", err)
	if claimedB.CanonicalPath != f.paths["root-b"] {
		t.Fatalf("claimed %s, want root-b %s", claimedB.CanonicalPath, f.paths["root-b"])
	}
	_, err = f.store.Runs.MarkComplete(t.Context(), claimedB, &scanoutput.Result{})
	testutil.FailErr(t, "complete B", err)

	if assessmentIsComplete(t, f.store, pass.ID) {
		t.Fatal("security_assessments.is_complete = true while root-a has not started")
	}
	view, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView while A waiting", err)
	if view.CurrentID == pass.ID {
		t.Fatalf("board promoted unfinished pass %s to CurrentID while root-a is waiting", pass.ID)
	}
	if view.LatestAttemptID != pass.ID {
		t.Fatalf("LatestAttemptID = %q, want %q", view.LatestAttemptID, pass.ID)
	}
	if view.LatestSummary == nil || view.LatestSummary.Status == api.CodeScanStatusComplete || view.LatestSummary.CompletedAt != nil || view.LatestSummary.CoverageStatus != "" {
		t.Fatalf("unfinished pass summary looks finished: %+v", view.LatestSummary)
	}
	overviewA, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a) while A waiting", err)
	if overviewA.Running == nil || overviewA.LastFull != nil {
		t.Fatalf("overview while A waiting = running:%v lastFull:%v, want running non-nil and lastFull nil", overviewA.Running, overviewA.LastFull)
	}
	if got := scannerStateByID(t, overviewA, sast).LastFullAt; got != nil {
		t.Fatalf("overview(root-a) LastFullAt = %v, want nil (took root-b completion time)", got)
	}
	receipt := readPassReceipt(t, f.store, pass.ID)
	if receipt.Status != api.CodeScanStatusPending {
		t.Fatalf("receipt status while A waiting = %s, want pending", receipt.Status)
	}
	for _, row := range f.totals(t, pass.ID, "root-a") {
		if row.ScopeComplete != 0 {
			t.Fatalf("records root-a ScopeComplete = %d while waiting, want 0", row.ScopeComplete)
		}
	}

	releaseBusyScanner(t, f, busyA)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	if !assessmentIsComplete(t, f.store, pass.ID) {
		t.Fatal("security_assessments.is_complete = false after both roots completed")
	}
	view, err = f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView after both complete", err)
	if view.CurrentID != pass.ID || view.CurrentSummary == nil || view.CurrentSummary.Status != api.CodeScanStatusComplete || view.CurrentSummary.CoverageStatus != api.ScanCoverageComplete {
		t.Fatalf("board after both complete = current:%q summary:%+v", view.CurrentID, view.CurrentSummary)
	}
	overviewA, err = f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a) after both complete", err)
	if overviewA.Running != nil || overviewA.LastFull == nil || overviewA.LastFull.CoverageStatus != api.ScanCoverageComplete {
		t.Fatalf("overview after both complete = running:%v lastFull:%+v", overviewA.Running, overviewA.LastFull)
	}
	if got := scannerStateByID(t, overviewA, sast).LastFullAt; got == nil {
		t.Fatal("overview(root-a) LastFullAt = nil after root-a completed")
	}
	receipt = readPassReceipt(t, f.store, pass.ID)
	if receipt.Status != api.CodeScanStatusComplete || receipt.CoverageStatus != api.ScanCoverageComplete {
		t.Fatalf("receipt after both complete = status:%s coverage:%s", receipt.Status, receipt.CoverageStatus)
	}
	for _, rootKey := range []string{"root-a", "root-b"} {
		for _, row := range f.totals(t, pass.ID, rootKey) {
			if row.ScopeComplete != 1 {
				t.Fatalf("records %s ScopeComplete = %d after completion, want 1", rootKey, row.ScopeComplete)
			}
		}
	}
}

func testTwoFolderAFinishesWhileBWaiting(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})
	busyB := claimBusyScanner(t, f, "root-b", sast)
	pass, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull", err)

	claimedA, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim A", err)
	if claimedA.CanonicalPath != f.paths["root-a"] {
		t.Fatalf("claimed %s, want root-a %s", claimedA.CanonicalPath, f.paths["root-a"])
	}
	_, err = f.store.Runs.MarkComplete(t.Context(), claimedA, &scanoutput.Result{})
	testutil.FailErr(t, "complete A", err)

	if assessmentIsComplete(t, f.store, pass.ID) {
		t.Fatal("security_assessments.is_complete = true while root-b has not started")
	}
	view, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView while B waiting", err)
	if view.CurrentID == pass.ID {
		t.Fatalf("board promoted unfinished pass %s to CurrentID while root-b is waiting", pass.ID)
	}
	if view.LatestAttemptID != pass.ID {
		t.Fatalf("LatestAttemptID = %q, want %q", view.LatestAttemptID, pass.ID)
	}
	if view.LatestSummary == nil || view.LatestSummary.Status == api.CodeScanStatusComplete || view.LatestSummary.CompletedAt != nil || view.LatestSummary.CoverageStatus != "" {
		t.Fatalf("unfinished pass summary looks finished while B waiting: %+v", view.LatestSummary)
	}
	overviewA, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a) while B waiting", err)
	if overviewA.Running == nil || overviewA.LastFull != nil {
		t.Fatalf("overview while B waiting = running:%v lastFull:%v", overviewA.Running, overviewA.LastFull)
	}
	receipt := readPassReceipt(t, f.store, pass.ID)
	if receipt.Status != api.CodeScanStatusPending {
		t.Fatalf("receipt status while B waiting = %s, want pending", receipt.Status)
	}
	for _, row := range f.totals(t, pass.ID, "root-b") {
		if row.ScopeComplete != 0 {
			t.Fatalf("records root-b ScopeComplete = %d while waiting, want 0", row.ScopeComplete)
		}
	}

	releaseBusyScanner(t, f, busyB)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	if !assessmentIsComplete(t, f.store, pass.ID) {
		t.Fatal("security_assessments.is_complete = false after B finished")
	}
	view, err = f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView after B finished", err)
	if view.CurrentID != pass.ID || view.CurrentSummary == nil || view.CurrentSummary.Status != api.CodeScanStatusComplete || view.CurrentSummary.CoverageStatus != api.ScanCoverageComplete {
		t.Fatalf("board after B finished = current:%q summary:%+v", view.CurrentID, view.CurrentSummary)
	}
	receipt = readPassReceipt(t, f.store, pass.ID)
	if receipt.Status != api.CodeScanStatusComplete || receipt.CoverageStatus != api.ScanCoverageComplete {
		t.Fatalf("receipt after B finished = status:%s coverage:%s", receipt.Status, receipt.CoverageStatus)
	}
}

func testTwoFolderOneFailed(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})
	pass, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull", err)

	for range 2 {
		claimed, err := f.store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim scan", err)
		if claimed.CanonicalPath == f.paths["root-a"] {
			_, err = f.store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
			testutil.FailErr(t, "complete A", err)
		} else {
			_, err = f.store.Runs.FinalizeFailure(t.Context(), claimed, api.CodeScanStatusFailed, "SCAN_ENGINE_FAILED", "engine failed")
			testutil.FailErr(t, "fail B", err)
		}
	}

	if assessmentIsComplete(t, f.store, pass.ID) {
		t.Fatal("security_assessments.is_complete = true when root-b failed")
	}
	view, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView with failed B", err)
	if view.CurrentID == pass.ID {
		t.Fatalf("board promoted failed pass %s to CurrentID", pass.ID)
	}
	if view.LatestSummary == nil || view.LatestSummary.Status != api.CodeScanStatusFailed || view.LatestSummary.CoverageStatus != api.ScanCoveragePartial {
		t.Fatalf("failed pass summary = %+v, want status=failed coverage=partial", view.LatestSummary)
	}
	overviewA, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a) with failed B", err)
	if overviewA.LastFull == nil || overviewA.LastFull.CoverageStatus != api.ScanCoveragePartial {
		t.Fatalf("overview LastFull = %+v, want coverage=partial", overviewA.LastFull)
	}
	receipt := readPassReceipt(t, f.store, pass.ID)
	if receipt.Status != api.CodeScanStatusFailed || receipt.CoverageStatus != api.ScanCoveragePartial {
		t.Fatalf("receipt with failed B = status:%s coverage:%s", receipt.Status, receipt.CoverageStatus)
	}
	for _, row := range f.totals(t, pass.ID, "root-b") {
		if row.ScopeComplete != 0 {
			t.Fatalf("records root-b ScopeComplete = %d after failure, want 0", row.ScopeComplete)
		}
	}
}

func testTwoFolderOneWithoutScanner(t *testing.T) {
	const sast, secrets = "lycaon-sast", "lycaon-secrets"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast, secrets},
		"root-b": {sast},
	})
	pass, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], nil, api.ScanTriggerManual,
		scanbase.FullScanContext{
			ProjectID:           passProject,
			AdditionalRootPaths: []string{f.paths["root-b"]},
			Categories:          []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecret},
		})
	testutil.FailErr(t, "RequestFull", err)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	if assessmentIsComplete(t, f.store, pass.ID) {
		t.Fatal("security_assessments.is_complete = true when root-b lacks a secrets scanner")
	}
	view, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView with uncovered root-b", err)
	if view.CurrentID == pass.ID {
		t.Fatalf("board promoted partially covered pass %s to CurrentID", pass.ID)
	}
	if view.LatestSummary == nil || view.LatestSummary.CoverageStatus != api.ScanCoveragePartial {
		t.Fatalf("partially covered pass summary = %+v, want coverage=partial", view.LatestSummary)
	}
	overviewA, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a)", err)
	if overviewA.LastFull == nil || overviewA.LastFull.CoverageStatus != api.ScanCoveragePartial {
		t.Fatalf("overview LastFull = %+v, want coverage=partial", overviewA.LastFull)
	}
	receipt := readPassReceipt(t, f.store, pass.ID)
	if receipt.CoverageStatus != api.ScanCoveragePartial || len(receipt.UncoveredRoots) != 1 {
		t.Fatalf("receipt = coverage:%s uncovered:%+v, want partial + 1 uncovered root", receipt.CoverageStatus, receipt.UncoveredRoots)
	}
	for _, row := range f.totals(t, pass.ID, "root-b") {
		if row.ScopeComplete != 0 {
			t.Fatalf("records root-b ScopeComplete = %d with missing category, want 0", row.ScopeComplete)
		}
	}
}

func testTwoFolderCompareByFolderAndScanner(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})
	pass1, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull pass1", err)
	for range 2 {
		claimed, err := f.store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim pass1", err)
		var res scanoutput.Result
		if claimed.CanonicalPath == f.paths["root-a"] {
			res.Findings = []api.SecurityFinding{findingstest.Finding("rule-a", api.FindingLevelHigh, "a1", "a.go", 10)}
			res.FindingsCount = 1
		}
		_, err = f.store.Runs.MarkComplete(t.Context(), claimed, &res)
		testutil.FailErr(t, "complete pass1", err)
	}

	// Change a file in each folder so pass2 captures fresh snapshots and runs new scans.
	for _, rootKey := range []string{"root-a", "root-b"} {
		testutil.FailErr(t, "update "+rootKey, os.WriteFile(filepath.Join(f.paths[rootKey], "main.go"), []byte("package main\n// pass2\n"), 0o600))
	}
	pass2, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull pass2", err)
	for range 2 {
		claimed, err := f.store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim pass2", err)
		var res scanoutput.Result
		if claimed.CanonicalPath == f.paths["root-b"] {
			res.Findings = []api.SecurityFinding{findingstest.Finding("rule-b", api.FindingLevelHigh, "b1", "b.go", 20)}
			res.FindingsCount = 1
		}
		_, err = f.store.Runs.MarkComplete(t.Context(), claimed, &res)
		testutil.FailErr(t, "complete pass2", err)
	}

	view, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView after pass2", err)
	if view.CurrentID != pass2.ID || view.PreviousID != pass1.ID {
		t.Fatalf("view = current:%q previous:%q, want %q / %q", view.CurrentID, view.PreviousID, pass2.ID, pass1.ID)
	}
	coord := scanbase.NewCoordinator(f.store, nil, nil)
	builder := &board.SnapshotBuilder{
		Repo:        repotest.NewProvider(t),
		Scans:       coord,
		ScanCompare: coord,
	}
	roots := []projectroot.RootRef{
		{ID: "root-a", Path: f.paths["root-a"], IsPrimary: true},
		{ID: "root-b", Path: f.paths["root-b"]},
	}
	snap, err := builder.Build(t.Context(), passProject, f.paths["root-a"], "sess-1", api.BoardDetailLevelCompact, roots)
	testutil.FailErr(t, "board.Build", err)
	if snap.Scans == nil || snap.Scans.Compare == nil {
		t.Fatalf("board Scans.Compare = nil (scans=%+v), want per-(folder,scanner) comparison", snap.Scans)
	}
	if snap.Scans.Compare.NewCount != 1 || snap.Scans.Compare.ResolvedCount != 1 {
		t.Fatalf("board Compare = %+v, want new=1 resolved=1 across both folders", snap.Scans.Compare)
	}
}

func TestBoardExcludesPassCoveringFolderOutsideProject(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})

	// Project 2 (folder A alone) runs an older pass over A with 1 finding in a_only.go.
	passA, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: "proj-a-only"})
	testutil.FailErr(t, "RequestFull passA", err)
	claimedA, err := f.store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim passA", err)
	_, err = f.store.Runs.MarkComplete(t.Context(), claimedA, &scanoutput.Result{
		Findings:      []api.SecurityFinding{findingstest.Finding("rule-a-only", api.FindingLevelHigh, "a only", "a_only.go", 7)},
		FindingsCount: 1,
	})
	testutil.FailErr(t, "complete passA", err)

	// Project 1 (folders A and B) runs a newer pass over A+B with 2 findings in B (b_secret.go) and 0 in A.
	for _, rootKey := range []string{"root-a", "root-b"} {
		testutil.FailErr(t, "update "+rootKey, os.WriteFile(filepath.Join(f.paths[rootKey], "main.go"), []byte("package main\n// passAB\n"), 0o600))
	}
	passAB, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull passAB", err)
	for range 2 {
		claimed, err := f.store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim passAB", err)
		var res scanoutput.Result
		if claimed.CanonicalPath == f.paths["root-b"] {
			res.Findings = []api.SecurityFinding{
				findingstest.Finding("rule-b-1", api.FindingLevelCritical, "b secret 1", "b_secret.go", 11),
				findingstest.Finding("rule-b-2", api.FindingLevelHigh, "b secret 2", "b_secret.go", 22),
			}
			res.FindingsCount = 2
		}
		_, err = f.store.Runs.MarkComplete(t.Context(), claimed, &res)
		testutil.FailErr(t, "complete passAB", err)
	}

	// Project 2's board (only folder A) must exclude passAB, never count or name B,
	// and still show its own older passA result.
	viewA, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"]})
	testutil.FailErr(t, "AssessmentView(A)", err)
	if viewA.LatestAttemptID != passA.ID || viewA.CurrentID != passA.ID {
		t.Fatalf("board(A) = latest:%q current:%q, want passA %q (must exclude passAB %q)", viewA.LatestAttemptID, viewA.CurrentID, passA.ID, passAB.ID)
	}
	if viewA.CurrentSummary == nil || viewA.CurrentSummary.FindingsCount != 1 {
		t.Fatalf("board(A) summary = %+v, want FindingsCount=1 from passA", viewA.CurrentSummary)
	}
	for _, loc := range viewA.CurrentSummary.TopLocations {
		if loc.URI == "b_secret.go" {
			t.Fatalf("board(A) TopLocations leaked folder B location: %+v", viewA.CurrentSummary.TopLocations)
		}
	}
	for _, s := range viewA.Current {
		if s.CanonicalPath == f.paths["root-b"] {
			t.Fatalf("board(A) Current scans leaked folder B scan: %+v", s)
		}
	}

	// Project 1's board (folders A and B) still sees passAB as current.
	viewAB, err := f.store.Findings.AssessmentView(t.Context(), []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "AssessmentView(A,B)", err)
	if viewAB.CurrentID != passAB.ID || viewAB.CurrentSummary == nil || viewAB.CurrentSummary.FindingsCount != 2 {
		t.Fatalf("board(A,B) = current:%q summary:%+v, want passAB %q with FindingsCount=2", viewAB.CurrentID, viewAB.CurrentSummary, passAB.ID)
	}
}

func TestOverviewOfBothFoldersAfterJointPassAndSingleFolderProject(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})

	// Project 2 (folder A alone) runs an older pass over A.
	passA, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: "proj-a-only"})
	testutil.FailErr(t, "RequestFull passA", err)
	completeCadenceScans(t, f.svc, f.store)

	// Project 1 (folders A and B) runs a joint pass over A and B.
	for _, rootKey := range []string{"root-a", "root-b"} {
		testutil.FailErr(t, "update "+rootKey, os.WriteFile(filepath.Join(f.paths[rootKey], "main.go"), []byte("package main\n// joint\n"), 0o600))
	}
	passAB, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull passAB", err)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	// Overview of folder A in Project 1 must see passAB as LastFull with complete coverage.
	overviewA, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a in proj-1)", err)
	if overviewA.LastFull == nil || overviewA.LastFull.AssessmentID != passAB.ID || overviewA.Coverage != api.ScanCoverageComplete {
		t.Fatalf("overview(root-a in proj-1) = lastFull:%+v coverage:%s, want passAB %q complete", overviewA.LastFull, overviewA.Coverage, passAB.ID)
	}

	// Overview of folder B in Project 1 must see passAB as LastFull with complete coverage.
	overviewB, err := f.svc.SecurityOverview(t.Context(), f.paths["root-b"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-b)", err)
	if overviewB.LastFull == nil || overviewB.LastFull.AssessmentID != passAB.ID {
		t.Fatalf("overview(root-b) LastFull = %+v, want passAB %q", overviewB.LastFull, passAB.ID)
	}
	if overviewB.Coverage != api.ScanCoverageComplete {
		t.Fatalf("overview(root-b) Coverage = %s, want complete", overviewB.Coverage)
	}
	if got := scannerStateByID(t, overviewB, sast).LastFullAt; got == nil {
		t.Fatal("overview(root-b) LastFullAt = nil after joint pass completed")
	}

	// Overview of folder A in Project 2 (which has only A) must exclude passAB and show passA.
	overviewAOnly, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"]})
	testutil.FailErr(t, "SecurityOverview(root-a only)", err)
	if overviewAOnly.LastFull == nil || overviewAOnly.LastFull.AssessmentID != passA.ID {
		t.Fatalf("overview(proj-a-only) LastFull = %+v, want passA %q (must exclude passAB %q)", overviewAOnly.LastFull, passA.ID, passAB.ID)
	}
}

func TestScanTotalsForPassReportsNotCompletedWhenFolderLacksScanner(t *testing.T) {
	const sast, secrets = "lycaon-sast", "lycaon-secrets"
	f := newPassFixture(t, map[string][]string{
		"root-a": {secrets},
		"root-b": {sast},
	})
	pass, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], nil, api.ScanTriggerManual,
		scanbase.FullScanContext{
			WorkflowRunID:       passRun,
			SessionID:           passSession,
			ProjectID:           passProject,
			AdditionalRootPaths: []string{f.paths["root-b"]},
			Categories:          []api.ScanCategory{api.ScanCategorySecret},
		})
	testutil.FailErr(t, "RequestFull secrets-only", err)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{Coordinator: f.svc.Coordinator, Passes: f.store.FullPasses}).BindRoot(readers, scanrecords.RootScope{
		Readable: allPaths, ProjectID: passProject, RootID: "root-b", RootIncarnation: "inc-root-b",
		CanonicalPath: f.paths["root-b"], Audience: scanbase.SessionProofAudience(passSession),
	}, passSession)
	rows, incomplete, err := readers.ScanTotalsForPass(t.Context(), recordrelations.Request{Equal: map[string]any{"pass_id": pass.ID}})
	testutil.FailErr(t, "ScanTotalsForPass root-b", err)
	if len(rows) != 0 {
		t.Fatalf("root-b without scanner should not invent scanner rows, got %+v", rows)
	}
	foundGap := false
	for _, gap := range incomplete {
		if gap.Reason == recordrelations.ReasonNotCompleted && gap.Subject == "root-b" && gap.Count == 1 {
			foundGap = true
		}
	}
	if !foundGap {
		t.Fatalf("ScanTotalsForPass(root-b) incomplete = %+v, want ReasonNotCompleted count=1 for root-b", incomplete)
	}
}

func TestOverviewOfAWhenFolderBIsMissingOnDisk(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})
	passAB, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull passAB", err)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	// Disconnect / remove folder B from disk; overview of A must still succeed.
	testutil.FailErr(t, "remove root-b", os.RemoveAll(f.paths["root-b"]))
	overviewA, err := f.svc.SecurityOverview(t.Context(), f.paths["root-a"], nil, []string{f.paths["root-a"], f.paths["root-b"]})
	testutil.FailErr(t, "SecurityOverview(root-a) with root-b gone", err)
	if overviewA.LastFull == nil || overviewA.LastFull.AssessmentID != passAB.ID {
		t.Fatalf("overview(root-a) with root-b gone = %+v, want passAB %q", overviewA.LastFull, passAB.ID)
	}
}

func TestBoardAndOverviewAgreeOverSamePasses(t *testing.T) {
	const sast = "lycaon-sast"
	f := newPassFixture(t, map[string][]string{
		"root-a": {sast},
		"root-b": {sast},
	})
	passA, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: "proj-a-only"})
	testutil.FailErr(t, "RequestFull passA", err)
	completeCadenceScans(t, f.svc, f.store)

	for _, rootKey := range []string{"root-a", "root-b"} {
		testutil.FailErr(t, "update "+rootKey, os.WriteFile(filepath.Join(f.paths[rootKey], "main.go"), []byte("package main\n// joint-table\n"), 0o600))
	}
	passAB, err := f.svc.RequestFull(t.Context(), f.paths["root-a"], []string{sast}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: passProject, AdditionalRootPaths: []string{f.paths["root-b"]}})
	testutil.FailErr(t, "RequestFull passAB", err)
	for range 8 {
		completeCadenceScans(t, f.svc, f.store)
		f.svc.Tick(t.Context())
	}

	cases := []struct {
		name         string
		folder       string
		projectPaths []string
		wantPassID   string
	}{
		{name: "proj_ab_root_a", folder: f.paths["root-a"], projectPaths: []string{f.paths["root-a"], f.paths["root-b"]}, wantPassID: passAB.ID},
		{name: "proj_ab_root_b", folder: f.paths["root-b"], projectPaths: []string{f.paths["root-a"], f.paths["root-b"]}, wantPassID: passAB.ID},
		{name: "proj_a_only", folder: f.paths["root-a"], projectPaths: []string{f.paths["root-a"]}, wantPassID: passA.ID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view, err := f.store.Findings.AssessmentView(t.Context(), tc.projectPaths)
			testutil.FailErr(t, "AssessmentView", err)
			overview, err := f.svc.SecurityOverview(t.Context(), tc.folder, nil, tc.projectPaths)
			testutil.FailErr(t, "SecurityOverview", err)
			if view.CurrentID != tc.wantPassID {
				t.Fatalf("board CurrentID = %q, want %q", view.CurrentID, tc.wantPassID)
			}
			if overview.LastFull == nil || overview.LastFull.AssessmentID != tc.wantPassID {
				t.Fatalf("overview LastFull = %+v, want %q", overview.LastFull, tc.wantPassID)
			}
		})
	}
}

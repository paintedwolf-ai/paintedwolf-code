package records_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedRunningPassForViewTest(
	t *testing.T,
	ctx context.Context,
	sqlStore *scanbase.SQLStore,
	projectID, rootID, rootPath, passID, scanID string,
	startOrder int64,
	at time.Time,
) *api.CodeScan {
	t.Helper()
	testutil.FailErr(t, "insert scan "+scanID, sqlStore.Runs.Insert(ctx, snapshotTestScan(scanID, passID, rootPath, "opengrep", at), nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan "+scanID, err)
	if claimed == nil || claimed.ID != scanID {
		t.Fatalf("claimed = %+v, want %s", claimed, scanID)
	}
	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep"},
	}}
	testutil.FailErr(t, "insert pass "+passID, sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: at, RequiredRoots: reqRoots, StartOrder: startOrder,
	}))
	testutil.FailErr(t, "bind scan "+scanID, sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))
	return claimed
}

// TestStatementReadViewBothOrdersAndTwoPassJoin verifies that one SQL statement
// shares a single pinned read snapshot across scan_passes, scan_totals_for_pass,
// and scan_runs in either reading order and across two distinct pass IDs.
func TestStatementReadViewBothOrdersAndTwoPassJoin(t *testing.T) {
	const (
		rootPath  = "/repo/view-orders"
		projectID = "proj-view-orders"
		rootID    = "root-view-orders"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 14, 0, 0, 0, time.UTC)

	runCase := func(t *testing.T, name, query, wantBefore, wantAfter string) {
		t.Helper()
		ctx := t.Context()
		rawDB := testdbfixture.Open(t, "view-orders-"+name+".db")
		hook := &readSnapshotHookHandle{ReadHandle: rawDB}
		sqlStore := scanbase.NewSQLStore(hook)
		coord := scanbase.NewCoordinator(sqlStore, nil, nil)

		c1 := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-1", "scan-1", 1, t0)
		c2 := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-2", "scan-2", 2, t0.Add(time.Minute))

		prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scanrecords.RootScope{
			ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
			CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
		}, "sess-orders")

		var once sync.Once
		var finErr error
		hook.onBeginRead = func(call int) {
			if call != 1 {
				return
			}
			once.Do(func() {
				done := make(chan struct{})
				go func() {
					defer close(done)
					if _, err := sqlStore.Runs.FinalizeCompleteJSON(context.Background(), c1, resultJSON, findings, nil, api.ScanCoverageComplete); err != nil {
						finErr = err
						return
					}
					_, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), c2, resultJSON, findings, nil, api.ScanCoverageComplete)
				}()
				<-done
			})
		}

		out, _, err := recordtest.Query(ctx, readers, false, query)
		testutil.FailErr(t, name+" query", err)
		testutil.FailErr(t, name+" concurrent finalize", finErr)
		if out != wantBefore && out != wantAfter {
			t.Errorf("%s mixed snapshot = %q, want %q or %q", name, out, wantBefore, wantAfter)
		}
		if hook.calls.Load() != 1 {
			t.Errorf("%s opened %d read snapshots, want 1", name, hook.calls.Load())
		}
	}

	t.Run("passes_then_totals", func(t *testing.T) {
		runCase(t, "p2t",
			"SELECT p.pass_id, p.state, t.state, t.finding_count FROM scan_passes p JOIN scan_totals_for_pass(p.pass_id) t WHERE p.pass_id = 'pass-1'",
			"pass-1|running|running|0",
			"pass-1|settled|complete|1",
		)
	})

	t.Run("totals_then_passes", func(t *testing.T) {
		runCase(t, "t2p",
			"SELECT t.state, t.finding_count, p.state FROM scan_totals_for_pass('pass-1') t JOIN scan_passes p ON p.pass_id = 'pass-1'",
			"running|0|running",
			"complete|1|settled",
		)
	})

	t.Run("two_passes_and_runs_join", func(t *testing.T) {
		runCase(t, "two-pass",
			"SELECT p.pass_id, p.state, t.state, r.state FROM scan_passes p JOIN scan_totals_for_pass(p.pass_id) t JOIN scan_runs r ON r.scan_id = t.scan_id ORDER BY p.pass_id",
			"pass-1|running|running|running\npass-2|running|running|running",
			"pass-1|settled|complete|complete\npass-2|settled|complete|complete",
		)
	})
}

// TestStatementReadViewLifecycleAndPoolRelease verifies that a new commit
// between two statements on one binding is visible only to the second, and that
// errored/aborted statements release their read view so subsequent statements
// never exhaust the 8-connection reader pool.
func TestStatementReadViewLifecycleAndPoolRelease(t *testing.T) {
	const (
		rootPath  = "/repo/view-life"
		projectID = "proj-view-life"
		rootID    = "root-view-life"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 15, 0, 0, 0, time.UTC)

	ctx := t.Context()
	_, sqlStore, coord := openRealScanRecordsStore(t)
	claimed := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-life", "scan-life", 1, t0)

	spy := &countingPassStore{FullPassStore: sqlStore.FullPasses}
	prov := &scanrecords.Provider{Coordinator: coord, Passes: spy}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
		CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
	}, "sess-life")

	first, _, err := recordtest.Query(ctx, readers, false,
		"SELECT p.state, t.finding_count FROM scan_passes p JOIN scan_totals_for_pass(p.pass_id) t")
	testutil.FailErr(t, "first statement", err)
	if first != "running|0" {
		t.Fatalf("first statement = %q, want running|0", first)
	}

	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize between statements", err)

	second, _, err := recordtest.Query(ctx, readers, false,
		"SELECT p.state, SUM(t.finding_count) FROM scan_passes p JOIN scan_totals_for_pass(p.pass_id) t GROUP BY p.state")
	testutil.FailErr(t, "second statement", err)
	if second != "settled|1" {
		t.Fatalf("second statement = %q, want settled|1", second)
	}

	// Aborted/errored statements beyond the 8-connection reader pool limit must
	// each release their snapshot cleanly via End().
	for i := range 12 {
		_, _, qErr := recordtest.Query(ctx, readers, false,
			fmt.Sprintf("SELECT state FROM scan_totals_for_pass('missing-pass-%d')", i))
		if qErr == nil {
			t.Fatalf("iteration %d: expected error for missing pass", i)
		}
	}

	afterErrors, _, err := recordtest.Query(ctx, readers, false, "SELECT state FROM scan_passes")
	testutil.FailErr(t, "statement after errors", err)
	if afterErrors != "settled" {
		t.Fatalf("statement after errors = %q, want settled", afterErrors)
	}
	if opened, closed := spy.openViewCalls.Load(), spy.closeViewCalls.Load(); opened == 0 || opened != closed {
		t.Fatalf("read view leak: opened=%d closed=%d", opened, closed)
	}
}

// TestStatementReadViewSkipsUnrelatedHistoryDetail proves that filtered
// scan_status and scan_totals_for_pass reads do not decode result_json or
// hydrate scan_run_facts for unrelated historical passes.
func TestStatementReadViewSkipsUnrelatedHistoryDetail(t *testing.T) {
	const (
		rootPath  = "/repo/view-hist"
		projectID = "proj-view-hist"
		rootID    = "root-view-hist"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.ok", Level: api.FindingLevelHigh, Message: "ok",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-ok"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/ok.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 16, 0, 0, 0, time.UTC)

	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	cOld := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-old", "scan-old", 1, t0)
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, cOld, resultJSON, findings, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize old", err)

	// Put a valid JSON scalar in the unrelated historical scan's result_json
	// (passes SQLite json_valid CHECK, but fails object decode if hydrated).
	_, err = store.ExecContext(ctx, `UPDATE code_scans SET result_json = '"not-an-object"' WHERE id = 'scan-old'`)
	testutil.FailErr(t, "set incompatible old result_json", err)

	cNew := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-new", "scan-new", 2, t0.Add(time.Minute))
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, cNew, resultJSON, findings, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize new", err)
	testutil.FailErr(t, "record proof new", sqlStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-new", RootID: rootID, Incarnation: "inc-1", Audience: scanbase.PassCompletionAudience,
		Complete: true, ProofDigest: "d-new",
	}))

	spy := &countingPassStore{FullPassStore: sqlStore.FullPasses}
	prov := &scanrecords.Provider{Coordinator: coord, Passes: spy}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
		CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
	}, "sess-hist")
	prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{
		ProjectID: projectID, SessionID: "sess-hist", Authorized: true,
		Folders: []scanfindings.InventoryScope{{RootPath: rootPath}},
	}))

	totOut, _, err := recordtest.Query(ctx, readers, false,
		"SELECT state, SUM(finding_count) FROM scan_totals_for_pass('pass-new') GROUP BY state")
	testutil.FailErr(t, "scan_totals_for_pass on pass-new", err)
	if totOut != "complete|1" {
		t.Fatalf("scan_totals_for_pass = %q, want complete|1", totOut)
	}
	if spy.passDetailCalls.Load() != 1 {
		t.Fatalf("scan_totals_for_pass hydrated %d passes, want 1", spy.passDetailCalls.Load())
	}

	// Verify PassesForScope itself keeps unrelated passes scalar-only (no
	// Result JSON decode and no finding hydration).
	view, err := sqlStore.FullPasses.OpenReadView(ctx)
	testutil.FailErr(t, "open read view", err)
	defer view.Close()
	scoped, err := view.PassesForScope(ctx, projectID, rootID, "inc-1", rootPath)
	testutil.FailErr(t, "PassesForScope", err)
	for _, item := range scoped {
		if item.FindingsHydrated {
			t.Fatalf("PassesForScope hydrated pass %s unexpectedly", item.Pass.PassID)
		}
		for _, sc := range item.Scans {
			if sc.Result != nil || len(sc.Findings) > 0 {
				t.Fatalf("PassesForScope decoded detail on scan %s unexpectedly", sc.ID)
			}
		}
	}

	statusOut, _, err := recordtest.Query(ctx, readers, true,
		"SELECT state, open_count FROM scan_status WHERE pass_id = 'pass-new' AND severity = 'high'")
	testutil.FailErr(t, "scan_status on pass-new", err)
	if statusOut != "settled|1" {
		t.Fatalf("scan_status = %q, want settled|1", statusOut)
	}
}

// TestScanStatusUnknownCountsNeverFallBackToRawSummary proves that when a
// restricted reader's counts cannot be checked (pruned detail), scan_status
// reports NULL open_count and not_retained rather than falling back to raw
// FindingsByLevel.
func TestScanStatusUnknownCountsNeverFallBackToRawSummary(t *testing.T) {
	const (
		rootPath  = "/repo/view-pruned"
		projectID = "proj-view-pruned"
		rootID    = "root-view-pruned"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.secret", Level: api.FindingLevelHigh, Message: "hidden",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-secret"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "secret/key.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 17, 0, 0, 0, time.UTC)

	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	claimed := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-pruned", "scan-pruned", 1, t0)
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize pruned", err)
	testutil.FailErr(t, "record proof pruned", sqlStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-pruned", RootID: rootID, Incarnation: "inc-1", Audience: scanbase.PassCompletionAudience,
		Complete: true, ProofDigest: "d-pruned",
	}))
	_, err = store.ExecContext(ctx, `UPDATE code_scans SET result_json = NULL, ingest_json = NULL, guidance_json = NULL WHERE id = 'scan-pruned'`)
	testutil.FailErr(t, "clear scan detail columns", err)
	_, err = store.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id = 'scan-pruned'`)
	testutil.FailErr(t, "delete finding set", err)
	_, err = store.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail','scan-pruned',?,'2026-04-02T17:05:00Z','retention_policy')`, projectID)
	testutil.FailErr(t, "insert pruned marker", err)

	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{
		ProjectID: projectID, SessionID: "sess-pruned", Authorized: true,
		Folders: []scanfindings.InventoryScope{{
			RootPath:   rootPath,
			Restricted: true,
			Readable:   func(path string) bool { return path == "pkg/ok.go" },
		}},
	}))

	out, res, err := recordtest.Query(ctx, readers, true,
		"SELECT state, COALESCE(CAST(open_count AS TEXT), '<NULL>') FROM scan_status WHERE pass_id = 'pass-pruned' AND severity = 'high'")
	testutil.FailErr(t, "scan_status pruned restricted", err)
	if out != "settled|<NULL>" {
		t.Fatalf("scan_status pruned restricted = %q, want settled|<NULL> (must not fall back to raw FindingsByLevel)", out)
	}
	if !hasGapReason(res.Coverage, recordrelations.ReasonNotRetained) {
		t.Errorf("scan_status pruned restricted missing not_retained gap: coverage=%+v", res.Coverage)
	}
}

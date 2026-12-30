package records_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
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
		var hookFired atomic.Bool
		var finWon1, finWon2 bool
		var finErr error
		hook.onBeginRead = func(call int) {
			if call != 1 {
				return
			}
			once.Do(func() {
				hookFired.Store(true)
				done := make(chan struct{})
				go func() {
					defer close(done)
					var err error
					finWon1, err = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), c1, resultJSON, findings, nil, api.ScanCoverageComplete)
					if err != nil {
						finErr = err
						return
					}
					finWon2, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), c2, resultJSON, findings, nil, api.ScanCoverageComplete)
				}()
				<-done
			})
		}

		out, _, err := recordtest.Query(ctx, readers, false, query)
		testutil.FailErr(t, name+" query", err)
		testutil.FailErr(t, name+" concurrent finalize", finErr)
		if !hookFired.Load() {
			t.Fatalf("%s: snapshot read hook never fired", name)
		}
		if !finWon1 || !finWon2 {
			t.Fatalf("%s: concurrent finalize lost: won1=%v won2=%v", name, finWon1, finWon2)
		}
		if out != wantBefore && out != wantAfter {
			t.Errorf("%s mixed snapshot = %q, want %q or %q", name, out, wantBefore, wantAfter)
		}
		if hook.calls.Load() != 1 {
			t.Errorf("%s opened %d read snapshots, want 1", name, hook.calls.Load())
		}
		for _, id := range []string{"scan-1", "scan-2"} {
			after, err := sqlStore.Reads.Get(ctx, id)
			testutil.FailErr(t, name+" read finalized "+id, err)
			if after == nil || after.Status != api.CodeScanStatusComplete {
				t.Fatalf("%s: %s status after finalize = %+v, want complete", name, id, after)
			}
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

type dbBackedAccounting struct {
	store  db.Handle
	scanID string
	scan   api.CodeScan
}

func (a dbBackedAccounting) RunInventory(ctx context.Context, _ string, _ scanfindings.InventoryScope) (scanrecords.RunInventory, error) {
	// Perform real reads through both QueryRowContext and InReadSnapshot on the
	// same durable store that holds the statement's pinned scan read view.
	var count int
	if err := a.store.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_scans WHERE id = ?`, a.scanID).Scan(&count); err != nil {
		return scanrecords.RunInventory{}, err
	}
	if err := db.InReadSnapshot(ctx, a.store, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_scans WHERE id = ?`, a.scanID).Scan(&count)
	}); err != nil {
		return scanrecords.RunInventory{}, err
	}
	return scanrecords.RunInventory{ScanIDs: []string{a.scanID}, Revision: fmt.Sprintf("rev-%d", count)}, nil
}

func (a dbBackedAccounting) PreviewAccounting(ctx context.Context, _ string, _ scanfindings.InventoryScope, _ scanfindings.SetAside, _ string) (scanrecords.AccountingPreview, error) {
	var count int
	if err := a.store.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_scans WHERE id = ?`, a.scanID).Scan(&count); err != nil {
		return scanrecords.AccountingPreview{}, err
	}
	return scanrecords.AccountingPreview{
		InventoryRevision: fmt.Sprintf("rev-%d", count),
		WorkflowRevision:  "wf-1",
		ScopeComplete:     true,
		Rows:              []scanrecords.AccountingRow{{GroupID: "g-1", Status: "unaccounted", Selected: true}},
		Scans:             []api.CodeScan{a.scan},
	}, nil
}

// TestStatementReadViewAccountingAndOverlappingStatements proves that
// scan_groups (calling DB-backed Accounting.RunInventory), scan_accounting
// (calling DB-backed PreviewAccounting), scan_findings (calling DB-backed
// ScannedDigest), and scan_status (calling DB-backed sessionScope) reuse the
// statement's single pinned reader transaction without pool re-entry, even
// under 12 overlapping statements exceeding the 8-connection reader pool.
func TestStatementReadViewAccountingAndOverlappingStatements(t *testing.T) {
	const (
		rootPath  = "/repo/view-acct"
		projectID = "proj-view-acct"
		rootID    = "root-view-acct"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.acct", Level: api.FindingLevelHigh, Message: "acct finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-acct"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/acct.go", StartLine: 10}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 18, 0, 0, 0, time.UTC)

	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "view-acct.db")
	hook := &readSnapshotHookHandle{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	claimed := seedRunningPassForViewTest(t, ctx, sqlStore, projectID, rootID, rootPath, "pass-acct", "scan-acct", 1, t0)
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize acct scan", err)
	finalized, err := sqlStore.Reads.Get(ctx, "scan-acct")
	testutil.FailErr(t, "get finalized acct scan", err)
	testutil.FailErr(t, "record proof acct", sqlStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-acct", RootID: rootID, Incarnation: "inc-1", Audience: scanbase.PassCompletionAudience,
		Complete: true, ProofDigest: "d-acct",
	}))

	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      sqlStore.FullPasses,
		Accounting:  dbBackedAccounting{store: rawDB, scanID: "scan-acct", scan: *finalized},
		ScannedDigest: func(ctx context.Context, revision, _, _ string) string {
			var n int
			_ = db.InReadSnapshot(ctx, rawDB, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_scans WHERE id = 'scan-acct'`).Scan(&n)
			})
			return fmt.Sprintf("%s:%d", revision, n)
		},
	}

	makeReaders := func() *recordrelations.Readers {
		r := &recordrelations.Readers{}
		prov.BindRoot(r, scanrecords.RootScope{
			ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
			CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
		}, "sess-acct")
		prov.BindSession(r, func(ctx context.Context) (scanrecords.SessionSummaryScope, error) {
			var n int
			if err := db.InReadSnapshot(ctx, rawDB, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM code_scans WHERE id = 'scan-acct'`).Scan(&n)
			}); err != nil {
				return scanrecords.SessionSummaryScope{}, err
			}
			return scanrecords.SessionSummaryScope{
				ProjectID: projectID, SessionID: "sess-acct", Authorized: true,
				Folders: []scanfindings.InventoryScope{{RootPath: rootPath}},
			}, nil
		})
		return r
	}

	// Single statement joining scan_groups (Accounting.RunInventory), scan_findings
	// (ScannedDigest), and scan_passes must open exactly ONE snapshot.
	hook.calls.Store(0)
	out, _, err := recordtest.Query(ctx, makeReaders(), false,
		"SELECT g.inventory_revision, f.artifact_digest, p.state FROM scan_groups g JOIN scan_findings f ON f.scan_id = g.scan_id JOIN scan_passes p ON p.pass_id = 'pass-acct'")
	testutil.FailErr(t, "joined groups+findings+passes", err)
	if out != "rev-1|snap-pass-acct:1|settled" {
		t.Fatalf("joined groups+findings+passes = %q, want rev-1|snap-pass-acct:1|settled", out)
	}
	if hook.calls.Load() != 1 {
		t.Fatalf("joined groups+findings+passes opened %d snapshots, want 1", hook.calls.Load())
	}

	// scan_accounting (PreviewAccounting + runPasses + runGaps) also shares ONE snapshot.
	acctOut, _, err := recordtest.Query(ctx, makeReaders(), false,
		"SELECT group_id, scope_complete FROM scan_accounting('', '')")
	testutil.FailErr(t, "scan_accounting", err)
	if acctOut != "g-1|1" {
		t.Fatalf("scan_accounting = %q, want g-1|1", acctOut)
	}

	// 12 concurrent overlapping statements (exceeding the 8-connection reader pool)
	// running scan_groups + Accounting.RunInventory and scan_status must all finish
	// cleanly without deadlocking.
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				res, _, qErr := recordtest.Query(ctx, makeReaders(), false,
					"SELECT g.inventory_revision, p.state FROM scan_groups g JOIN scan_passes p ON p.pass_id = 'pass-acct'")
				if qErr != nil {
					errs <- fmt.Errorf("worker %d groups: %w", idx, qErr)
					return
				}
				if res != "rev-1|settled" {
					errs <- fmt.Errorf("worker %d groups = %q, want rev-1|settled", idx, res)
				}
				return
			}
			res, _, qErr := recordtest.Query(ctx, makeReaders(), true,
				"SELECT state, open_count FROM scan_status WHERE pass_id = 'pass-acct' AND severity = 'high'")
			if qErr != nil {
				errs <- fmt.Errorf("worker %d status: %w", idx, qErr)
				return
			}
			if res != "settled|1" {
				errs <- fmt.Errorf("worker %d status = %q, want settled|1", idx, res)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

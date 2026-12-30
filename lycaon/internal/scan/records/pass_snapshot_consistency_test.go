package records_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// readSnapshotHookHandle pins each SQLite WAL read snapshot on BeginReadTx and
// fires onBeginRead after the snapshot is pinned, allowing a test to commit a
// concurrent write between snapshots without any global production callback.
type readSnapshotHookHandle struct {
	db.ReadHandle
	onBeginRead func(call int)
	calls       atomic.Int64
}

func (h *readSnapshotHookHandle) UnwrapHandle() db.Handle { return h.ReadHandle }

func (h *readSnapshotHookHandle) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := h.ReadHandle.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	var dummy int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM sqlite_master LIMIT 1").Scan(&dummy); err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, err
	}
	call := int(h.calls.Add(1))
	if h.onBeginRead != nil {
		h.onBeginRead(call)
	}
	return tx, nil
}

// TestPassAndScansReadFromOneSnapshot verifies through SQL that when the last
// scan of a running pass finishes concurrently during a read, both scan_status
// and scan_totals_for_pass observe either wholly before or wholly after, never
// a running pass paired with completed scan counts.
func TestPassAndScansReadFromOneSnapshot(t *testing.T) {
	const (
		rootPath  = "/repo/pass-snap"
		projectID = "proj-pass-snap"
		rootID    = "root-pass-snap"
		passID    = "pass-snap"
		scanID    = "scan-snap"
	)

	findings := []api.SecurityFinding{
		{
			RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
		},
		{
			RuleID: "r.two", Level: api.FindingLevelHigh, Message: "second",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-2"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}},
		},
	}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)

	setup := func(t *testing.T, name string) (*readSnapshotHookHandle, *recordrelations.Readers, *scanbase.SQLStore, *api.CodeScan) {
		t.Helper()
		ctx := t.Context()
		rawDB := testdbfixture.Open(t, "pass-snap-"+name+".db")
		hook := &readSnapshotHookHandle{ReadHandle: rawDB}
		sqlStore := scanbase.NewSQLStore(hook)
		coord := scanbase.NewCoordinator(sqlStore, nil, nil)
		t0 := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)

		rec := api.CodeScan{
			ID: scanID, AssessmentID: passID, CanonicalPath: rootPath,
			SourceSnapshotID: "snap-1", ScannerID: "opengrep",
			Categories: []api.ScanCategory{api.ScanCategorySAST}, Trigger: api.ScanTriggerManual,
			Status: api.CodeScanStatusPending, TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: "opengrep", Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			CreatedAt: t0,
		}
		testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim scan", err)
		if claimed == nil || claimed.ID != scanID {
			t.Fatalf("claimed = %+v, want %s", claimed, scanID)
		}

		reqRoots := []scanbase.RequiredRoot{{
			RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
			Scanners: []string{"opengrep"},
		}}
		testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
			ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep"},
			Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
		}))
		testutil.FailErr(t, "bind scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))

		prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scanrecords.RootScope{
			ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
			CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
		}, "sess-snap")
		prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{
			ProjectID: projectID, SessionID: "sess-snap", Authorized: true,
			Folders: []scanfindings.InventoryScope{{RootPath: rootPath}},
		}))
		return hook, readers, sqlStore, claimed
	}

	t.Run("scan_status", func(t *testing.T) {
		hook, readers, sqlStore, claimed := setup(t, "status")
		var once sync.Once
		var hookFired atomic.Bool
		var finWon bool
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
					finWon, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
				}()
				<-done
			})
		}

		out, res, err := recordtest.Query(t.Context(), readers, true,
			"SELECT state, COALESCE(CAST(open_count AS TEXT), '<NULL>') FROM scan_status WHERE pass_id = 'pass-snap' AND severity = 'high'")
		testutil.FailErr(t, "scan_status query", err)
		testutil.FailErr(t, "concurrent finalize", finErr)
		if !hookFired.Load() || !finWon {
			t.Fatalf("scan_status: hookFired=%v finWon=%v, want both true", hookFired.Load(), finWon)
		}

		// Must be wholly before (running + NULL + settling) or wholly after (settled + 2).
		switch out {
		case "running|<NULL>":
			if !hasGapReason(res.Coverage, recordrelations.ReasonSettling) {
				t.Errorf("scan_status running row missing settling gap: coverage=%+v", res.Coverage)
			}
		case "settled|2":
		default:
			t.Errorf("scan_status mixed snapshot: got %q coverage=%+v, want wholly before (running|<NULL> + settling) or wholly after (settled|2)", out, res.Coverage)
		}
		if after, err := sqlStore.Reads.Get(t.Context(), claimed.ID); err != nil || after == nil || after.Status != api.CodeScanStatusComplete {
			t.Fatalf("scan_status: after finalize = (%+v, %v), want complete", after, err)
		}
	})

	t.Run("scan_totals_for_pass", func(t *testing.T) {
		hook, readers, sqlStore, claimed := setup(t, "totals")
		var once sync.Once
		var hookFired atomic.Bool
		var finWon bool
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
					finWon, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
				}()
				<-done
			})
		}

		out, res, err := recordtest.Query(t.Context(), readers, false,
			"SELECT state, finding_count, scope_complete FROM scan_totals_for_pass('pass-snap')")
		testutil.FailErr(t, "scan_totals_for_pass query", err)
		testutil.FailErr(t, "concurrent finalize", finErr)
		if !hookFired.Load() || !finWon {
			t.Fatalf("scan_totals_for_pass: hookFired=%v finWon=%v, want both true", hookFired.Load(), finWon)
		}

		// Must be wholly before (running|0|0 + settling) or wholly after (complete|2|...).
		switch out {
		case "running|0|0":
			if !hasGapReason(res.Coverage, recordrelations.ReasonSettling) {
				t.Errorf("scan_totals_for_pass running row missing settling gap: coverage=%+v", res.Coverage)
			}
		case "complete|2|0", "complete|2|1":
		default:
			t.Errorf("scan_totals_for_pass mixed snapshot: got %q coverage=%+v, want wholly before (running|0|0 + settling) or wholly after", out, res.Coverage)
		}
		if hook.calls.Load() != 1 {
			t.Errorf("scan_totals_for_pass opened %d read snapshots, want 1", hook.calls.Load())
		}
		if after, err := sqlStore.Reads.Get(t.Context(), claimed.ID); err != nil || after == nil || after.Status != api.CodeScanStatusComplete {
			t.Fatalf("scan_totals_for_pass: after finalize = (%+v, %v), want complete", after, err)
		}
	})
}

// TestJoinLatestAttemptWithTotalsSharesOneSnapshot verifies that joining
// scan_latest_attempt with scan_totals_for_pass in one SQL statement shares a
// single SQLite read snapshot.
func TestJoinLatestAttemptWithTotalsSharesOneSnapshot(t *testing.T) {
	const (
		rootPath  = "/repo/pass-join"
		projectID = "proj-pass-join"
		rootID    = "root-pass-join"
		passID    = "pass-join"
		scanID    = "scan-join"
	)
	findings := []api.SecurityFinding{
		{
			RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
		},
		{
			RuleID: "r.two", Level: api.FindingLevelHigh, Message: "second",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-2"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}},
		},
	}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 12, 30, 0, 0, time.UTC)

	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "pass-snap-join.db")
	hook := &readSnapshotHookHandle{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, snapshotTestScan(scanID, passID, rootPath, "opengrep", t0), nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep"},
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind scan", sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))

	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
		CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
	}, "sess-join")

	var once sync.Once
	var hookFired atomic.Bool
	var finWon bool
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
				finWon, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
			}()
			<-done
		})
	}

	out, _, err := recordtest.Query(ctx, readers, false,
		"SELECT p.state, t.state, t.finding_count FROM scan_latest_attempt p JOIN scan_totals_for_pass(p.pass_id) t")
	testutil.FailErr(t, "join query", err)
	testutil.FailErr(t, "concurrent finalize", finErr)
	if !hookFired.Load() || !finWon {
		t.Fatalf("join: hookFired=%v finWon=%v, want both true", hookFired.Load(), finWon)
	}
	if out != "running|running|0" && out != "settled|complete|2" {
		t.Errorf("join mixed snapshot = %q, want running|running|0 or settled|complete|2", out)
	}
	if hook.calls.Load() != 1 {
		t.Errorf("join opened %d read snapshots, want 1", hook.calls.Load())
	}
	if after, err := sqlStore.Reads.Get(ctx, claimed.ID); err != nil || after == nil || after.Status != api.CodeScanStatusComplete {
		t.Fatalf("join: after finalize = (%+v, %v), want complete", after, err)
	}
}

func snapshotTestScan(id, passID, rootPath, scanner string, at time.Time) api.CodeScan {
	return api.CodeScan{
		ID: id, AssessmentID: passID, CanonicalPath: rootPath,
		SourceSnapshotID: "snap-" + passID, ScannerID: scanner,
		Categories: []api.ScanCategory{api.ScanCategorySAST}, Trigger: api.ScanTriggerManual,
		Status: api.CodeScanStatusPending, TargetKind: api.ScanTargetFull,
		ExecutionManifest: &api.ScanExecutionManifest{
			SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
			ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
			FingerprintScheme: api.ScanFingerprintScheme,
		},
		ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
		SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
		CreatedAt: at,
	}
}

// TestMissingMemberPhaseUsesSameSnapshot verifies that missing-member phase
// evidence comes from the same snapshot as scan rows without a second FullPass
// lookup.
func TestMissingMemberPhaseUsesSameSnapshot(t *testing.T) {
	const (
		rootPath  = "/repo/pass-missing"
		projectID = "proj-pass-missing"
		rootID    = "root-pass-missing"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 13, 0, 0, 0, time.UTC)

	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "pass-missing-member.db")
	hook := &readSnapshotHookHandle{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, snapshotTestScan("scan-og", "pass-two", rootPath, "opengrep", t0), nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep", "gitleaks"},
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-two", CanonicalPath: rootPath, Scanners: []string{"opengrep", "gitleaks"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind scan", sqlStore.FullPasses.BindFullPassScan(ctx, "pass-two", "scan-og"))
	testutil.FailErr(t, "set gitleaks owed", sqlStore.Series.UpsertSeries(ctx, scanbase.SeriesRow{
		CanonicalPath: rootPath, ScannerID: "gitleaks", DesiredPassID: "pass-two",
	}))

	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
		CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
	}, "sess-missing")

	var once sync.Once
	var hookFired atomic.Bool
	var finWon bool
	var finErr, clearErr error
	hook.onBeginRead = func(call int) {
		if call != 1 {
			return
		}
		once.Do(func() {
			hookFired.Store(true)
			done := make(chan struct{})
			go func() {
				defer close(done)
				finWon, finErr = sqlStore.Runs.FinalizeCompleteJSON(context.Background(), claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
				clearErr = sqlStore.Series.UpsertSeries(context.Background(), scanbase.SeriesRow{
					CanonicalPath: rootPath, ScannerID: "gitleaks",
				})
			}()
			<-done
		})
	}

	out, _, err := recordtest.Query(ctx, readers, false,
		"SELECT scanner, state, COALESCE(pass_phase, '') FROM scan_totals_for_pass('pass-two') ORDER BY scanner")
	testutil.FailErr(t, "totals with missing member", err)
	testutil.FailErr(t, "finalize", finErr)
	testutil.FailErr(t, "clear obligation", clearErr)
	if !hookFired.Load() || !finWon {
		t.Fatalf("missing-member: hookFired=%v finWon=%v, want both true", hookFired.Load(), finWon)
	}

	want := "gitleaks|pending|waiting_for_pass\nopengrep|running|"
	if out != want {
		t.Errorf("missing-member rows = %q, want %q", out, want)
	}
	if hook.calls.Load() != 1 {
		t.Errorf("missing-member scan_totals_for_pass opened %d read snapshots, want 1", hook.calls.Load())
	}
	if after, err := sqlStore.Reads.Get(ctx, claimed.ID); err != nil || after == nil || after.Status != api.CodeScanStatusComplete {
		t.Fatalf("missing-member: after finalize = (%+v, %v), want complete", after, err)
	}
}

// TestUnrelatedHistoricalPassFindingSetNotLoaded verifies that filtered
// scan_status and scan_totals_for_pass reads do not hydrate findings of
// unrelated historical passes.
func TestUnrelatedHistoricalPassFindingSetNotLoaded(t *testing.T) {
	const (
		rootPath  = "/repo/pass-bounded"
		projectID = "proj-pass-bounded"
		rootID    = "root-pass-bounded"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 13, 0, 0, 0, time.UTC)

	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "pass-bounded-hydrate.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep"},
	}}
	seedComplete := func(passID, scanID string, order int64, at time.Time) {
		testutil.FailErr(t, "insert "+scanID, sqlStore.Runs.Insert(ctx, snapshotTestScan(scanID, passID, rootPath, "opengrep", at), nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim "+scanID, err)
		_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
		testutil.FailErr(t, "finalize "+scanID, err)
		testutil.FailErr(t, "insert "+passID, sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
			ID: passID, CanonicalPath: rootPath, Scanners: []string{"opengrep"},
			Trigger: api.ScanTriggerManual, RequestedAt: at, RequiredRoots: reqRoots, StartOrder: order,
		}))
		testutil.FailErr(t, "bind "+scanID, sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))
	}
	seedComplete("pass-old", "scan-old", 1, t0)
	seedComplete("pass-new", "scan-new", 2, t0.Add(time.Minute))

	testutil.FailErr(t, "record proof pass-new", sqlStore.FullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID: "pass-new", RootID: rootID, Incarnation: "inc-1",
		Operation: "scan_totals_for_pass", Audience: scanbase.PassCompletionAudience,
		Complete: true, RecordedAt: t0.Add(2 * time.Minute).UTC().Format(time.RFC3339),
	}))

	// Delete the older pass's finding set row without marking it pruned so
	// hydrating scan-old's findings would fail with sql.ErrNoRows.
	_, err = rawDB.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id = ?`, "scan-old")
	testutil.FailErr(t, "break old finding set", err)

	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
		CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
	}, "sess-bounded")
	prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{
		ProjectID: projectID, SessionID: "sess-bounded", Authorized: true,
		Folders: []scanfindings.InventoryScope{{RootPath: rootPath}},
	}))

	statusOut, _, err := recordtest.Query(ctx, readers, true,
		"SELECT open_count FROM scan_status WHERE pass_id = 'pass-new' AND severity = 'high'")
	testutil.FailErr(t, "scan_status filtered to pass-new", err)
	if statusOut != "1" {
		t.Errorf("scan_status pass-new = %q, want 1", statusOut)
	}

	totalsOut, _, err := recordtest.Query(ctx, readers, false,
		"SELECT COALESCE(SUM(finding_count), 0) FROM scan_totals_for_pass('pass-new')")
	testutil.FailErr(t, "scan_totals_for_pass filtered to pass-new", err)
	if totalsOut != "1" {
		t.Errorf("scan_totals_for_pass pass-new = %q, want 1", totalsOut)
	}
}

// TestFolderListingAndPassesShareOneSnapshot verifies that completeScans reads
// folder scans and pass membership from one snapshot so a concurrent pending
// scan bind cannot hide an incomplete folder gap.
func TestFolderListingAndPassesShareOneSnapshot(t *testing.T) {
	const (
		rootPath  = "/repo/pass-folder"
		projectID = "proj-pass-folder"
		rootID    = "root-pass-folder"
	)
	findings := []api.SecurityFinding{{
		RuleID: "r.one", Level: api.FindingLevelHigh, Message: "first",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
	}}
	resultJSON, err := json.Marshal(map[string]any{"findings": findings})
	testutil.FailErr(t, "marshal result", err)
	t0 := time.Date(2026, 4, 2, 13, 0, 0, 0, time.UTC)

	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "pass-folder-snap.db")
	hook := &readSnapshotHookHandle{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
		Scanners: []string{"opengrep", "gitleaks"},
	}}
	testutil.FailErr(t, "insert og", sqlStore.Runs.Insert(ctx, snapshotTestScan("scan-og-done", "pass-folder", rootPath, "opengrep", t0), nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim og", err)
	_, err = sqlStore.Runs.FinalizeCompleteJSON(ctx, claimed, resultJSON, findings, nil, api.ScanCoverageComplete)
	testutil.FailErr(t, "finalize og", err)
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-folder", CanonicalPath: rootPath, Scanners: []string{"opengrep", "gitleaks"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "bind og", sqlStore.FullPasses.BindFullPassScan(ctx, "pass-folder", "scan-og-done"))

	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		ProjectID: projectID, RootID: rootID, RootIncarnation: "inc-1",
		CanonicalPath: rootPath, Audience: "coord", Readable: allPaths,
	}, "sess-folder")

	var once sync.Once
	var bindErr error
	hook.onBeginRead = func(call int) {
		if call != 1 {
			return
		}
		once.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				if err := sqlStore.Runs.Insert(context.Background(), snapshotTestScan("scan-gl-pend", "pass-folder", rootPath, "gitleaks", t0.Add(time.Second)), nil, ""); err != nil {
					bindErr = err
					return
				}
				bindErr = sqlStore.FullPasses.BindFullPassScan(context.Background(), "pass-folder", "scan-gl-pend")
			}()
			<-done
		})
	}

	_, res, err := recordtest.Query(ctx, readers, false, "SELECT scan_id FROM scan_findings")
	testutil.FailErr(t, "scan_findings folder listing", err)
	testutil.FailErr(t, "concurrent bind", bindErr)
	if !hasGapReason(res.Coverage, recordrelations.ReasonSettling) && !hasGapReason(res.Coverage, recordrelations.ReasonNotCompleted) && !hasGapReason(res.Coverage, recordrelations.ReasonNotStarted) {
		t.Errorf("folder listing lost gap on concurrent bind: coverage=%+v", res.Coverage)
	}
	if hook.calls.Load() != 1 {
		t.Errorf("folder listing opened %d read snapshots, want 1", hook.calls.Load())
	}
}

package records_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingPassStore struct {
	*scanbase.FullPassStore
	openViewCalls     atomic.Int64
	closeViewCalls    atomic.Int64
	listForScopeCalls atomic.Int64
	resolveScanCalls  atomic.Int64
	listScopedCalls   atomic.Int64
	passDetailCalls   atomic.Int64
}

func (c *countingPassStore) OpenReadSession(ctx context.Context) (scanrecords.PassReadSession, error) {
	view, err := c.OpenReadView(ctx)
	if err != nil {
		return nil, err
	}
	c.openViewCalls.Add(1)
	return &countingPassSession{PassReadView: view, store: c}, nil
}

type countingPassSession struct {
	*scanbase.PassReadView
	store *countingPassStore
}

func (s *countingPassSession) Close() {
	s.store.closeViewCalls.Add(1)
	s.PassReadView.Close()
}

func (s *countingPassSession) PassesForScope(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassWithScans, error) {
	s.store.listForScopeCalls.Add(1)
	return s.PassReadView.PassesForScope(ctx, projectID, rootID, incarnation, canonicalPath)
}

func (s *countingPassSession) PassDetail(ctx context.Context, passID, fallbackCanonicalPath string, hydrateFindings bool) (*scanbase.PassWithScans, error) {
	s.store.passDetailCalls.Add(1)
	return s.PassReadView.PassDetail(ctx, passID, fallbackCanonicalPath, hydrateFindings)
}

func (s *countingPassSession) ScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error) {
	s.store.listScopedCalls.Add(1)
	return s.PassReadView.ScopedScans(ctx, projectID, rootID, incarnation, canonicalPath, limit, hydrateFindings)
}

func (s *countingPassSession) ResolveScanPass(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error) {
	s.store.resolveScanCalls.Add(1)
	return s.PassReadView.ResolveScanPass(ctx, projectID, rootID, incarnation, canonicalPath, scanID)
}

func openRealScanRecordsStore(t *testing.T) (db.Handle, *scanbase.SQLStore, *scanbase.CoordinatorImpl) {
	t.Helper()
	store := testdbfixture.Open(t, "scan_records.db")
	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)
	return store, sqlStore, coord
}

func seedCompletedScan(t *testing.T, ctx context.Context, sqlStore *scanbase.SQLStore, canonicalPath, scannerID, fp, ruleID string) string {
	t.Helper()
	scanID := "scan-" + fp
	rec := api.CodeScan{
		ScanSource:    api.ScanSource{SourceSnapshotID: "snap-" + fp, SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope)},
		ID:            scanID,
		AssessmentID:  "assess-" + fp,
		CanonicalPath: canonicalPath,
		ScannerID:     scannerID,
		Categories:    []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
		Status:        api.CodeScanStatusPending,
		Trigger:       api.ScanTriggerManual,
		TargetKind:    api.ScanTargetFull,
		ExecutionManifest: &api.ScanExecutionManifest{
			SchemaVersion:         "v1",
			ScannerID:             scannerID,
			Engine:                "test",
			Driver:                "test",
			ScopeKind:             string(scancatalog.ScopeSourceDriver),
			DefinitionFingerprint: strings.Repeat("a", 64),
			FingerprintScheme:     api.ScanFingerprintScheme,
		},
		ExecutionFingerprint: strings.Repeat("b", 64),
		FingerprintScheme:    api.ScanFingerprintScheme,
		CreatedAt:            time.Now().UTC(),
	}
	testutil.FailErr(t, "insert "+fp, sqlStore.Runs.Insert(ctx, rec, nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim "+fp, err)
	if claimed == nil || claimed.ID != scanID {
		t.Fatalf("claimed scan = %+v, want %s", claimed, scanID)
	}
	res := &scanoutput.Result{
		FindingsCount: 1,
		Findings: []api.SecurityFinding{{
			RuleID:       ruleID,
			Level:        api.FindingLevelHigh,
			Message:      "finding " + fp,
			Fingerprints: api.SecurityFindingFingerprints{Primary: fp},
			Tool:         api.ToolDescriptor{DriverID: scannerID},
			Locations:    []api.SecurityFindingLocation{{URI: "shared.go", StartLine: 10}},
		}},
	}
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, res)
	testutil.FailErr(t, "complete "+fp, err)
	if !won {
		t.Fatalf("MarkComplete lost for %s", scanID)
	}
	return scanID
}

func bindScanToPass(t *testing.T, ctx context.Context, store db.Handle, passID, canonicalPath, scanID string, at time.Time) {
	t.Helper()
	ts := at.UTC().Format(time.RFC3339)
	_, err := store.ExecContext(ctx, `
		INSERT OR IGNORE INTO security_assessments (
			id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
			target_kind, target_paths_json, deleted_paths_json, trigger, created_at
		) VALUES (?, ?, 'snap-test', '["opengrep"]', 1, 'full', '[]', '[]', 'manual', ?)`,
		passID, canonicalPath, ts)
	testutil.FailErr(t, "insert security_assessment "+passID, err)
	_, err = store.ExecContext(ctx, `
		INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at)
		VALUES (?, ?, ?)`,
		passID, scanID, ts)
	testutil.FailErr(t, "bind assessment "+passID+"->"+scanID, err)
}

// TestOwnerScopingDeterministicPassSelectionOrder proves that when multiple
// authorized passes bind the same scan and their lexical and temporal order
// disagree, direct lookup, unfiltered listing, and join all select the exact
// same deterministic winning pass (started_at DESC, start_order DESC, id DESC).
func TestOwnerScopingDeterministicPassSelectionOrder(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	scanID := seedCompletedScan(t, ctx, sqlStore, "/repo/order", "opengrep", "fp-order", "rule.order")
	reqRoots := []scanbase.RequiredRoot{{
		RootID: "root-order", Incarnation: "inc-1", ProjectID: "proj-order", CanonicalPath: "/repo/order",
	}}

	// pass-z-earlier is lexically GREATER than pass-a-later, but temporally EARLIER.
	testutil.FailErr(t, "insert pass-z-earlier", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-z-earlier", CanonicalPath: "/repo/order", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "insert pass-a-later", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-a-later", CanonicalPath: "/repo/order", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(time.Hour), RequiredRoots: reqRoots, StartOrder: 2,
	}))
	bindScanToPass(t, ctx, store, "pass-z-earlier", "/repo/order", scanID, t0)
	bindScanToPass(t, ctx, store, "pass-a-later", "/repo/order", scanID, t0.Add(time.Hour))

	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      sqlStore.FullPasses,
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable:  allPaths,
		ProjectID: "proj-order", RootID: "root-order", RootIncarnation: "inc-1", CanonicalPath: "/repo/order",
	}, "sess-order")

	direct, err := runSQL(ctx, readers, false, fmt.Sprintf("SELECT scan_id, pass_id FROM scan_runs WHERE scan_id = '%s'", scanID))
	testutil.FailErr(t, "direct scan_runs", err)
	unfiltered, err := runSQL(ctx, readers, false, "SELECT scan_id, pass_id FROM scan_runs")
	testutil.FailErr(t, "unfiltered scan_runs", err)
	joined, err := runSQL(ctx, readers, false, "SELECT r.scan_id, r.pass_id, f.fingerprint FROM scan_runs r JOIN scan_findings f ON f.scan_id = r.scan_id")
	testutil.FailErr(t, "joined scan_runs+scan_findings", err)

	wantRun := scanID + "|pass-a-later"
	wantJoin := scanID + "|pass-a-later|fp-order"
	if direct != wantRun || unfiltered != wantRun || joined != wantJoin {
		t.Fatalf("pass selection order mismatch:\n  direct=%q\n  unfiltered=%q\n  joined=%q\n  want run=%q join=%q", direct, unfiltered, joined, wantRun, wantJoin)
	}
}

// TestStatementScopeIsolationOnReusedContext proves that per-statement caching
// is bound to an explicit SQL statement lifetime rather than caller context
// equality: reusing the exact same ctx across two SQL statements with a
// committed write between them observes the newly committed pass and scan.
func TestStatementScopeIsolationOnReusedContext(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: "root-ctx", Incarnation: "inc-1", ProjectID: "proj-ctx", CanonicalPath: "/repo/ctx",
	}}
	scan1 := seedCompletedScan(t, ctx, sqlStore, "/repo/ctx", "opengrep", "fp-ctx-1", "rule.ctx.1")
	testutil.FailErr(t, "insert pass-1", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-ctx-1", CanonicalPath: "/repo/ctx", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	bindScanToPass(t, ctx, store, "pass-ctx-1", "/repo/ctx", scan1, t0)

	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      sqlStore.FullPasses,
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable:  allPaths,
		ProjectID: "proj-ctx", RootID: "root-ctx", RootIncarnation: "inc-1", CanonicalPath: "/repo/ctx",
	}, "sess-ctx")

	// Statement 1 on ctx: sees scan1, does not see scan2 yet.
	got1, err := runSQL(ctx, readers, false, "SELECT scan_id FROM scan_runs")
	testutil.FailErr(t, "stmt1 scan_runs", err)
	if got1 != scan1 {
		t.Fatalf("stmt1 scan_runs = %q, want %q", got1, scan1)
	}

	// Commit scan2 and pass-ctx-2 after Statement 1 while reusing the exact same ctx.
	scan2 := seedCompletedScan(t, ctx, sqlStore, "/repo/ctx", "opengrep", "fp-ctx-2", "rule.ctx.2")
	// Until a pass binds scan2 it belongs to the folder alone, in both lookups.
	for _, where := range []string{" WHERE scan_id = '" + scan2 + "'", " WHERE pass_id IS NULL"} {
		outside, err := runSQL(ctx, readers, false, "SELECT scan_id || '|' || ifnull(pass_id, 'none') FROM scan_runs"+where)
		testutil.FailErr(t, "stmt2 scan outside every pass", err)
		if outside != scan2+"|none" {
			t.Fatalf("scan outside every pass%s = %q, want %s with no pass", where, outside, scan2)
		}
	}

	testutil.FailErr(t, "insert pass-2", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-ctx-2", CanonicalPath: "/repo/ctx", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(time.Minute), RequiredRoots: reqRoots, StartOrder: 2,
	}))
	bindScanToPass(t, ctx, store, "pass-ctx-2", "/repo/ctx", scan2, t0.Add(time.Minute))

	// Statement 3 reuses the exact same ctx and readers: must see scan2 via both direct lookup and list.
	directAfter, err := runSQL(ctx, readers, false, fmt.Sprintf("SELECT scan_id, pass_id FROM scan_runs WHERE scan_id = '%s'", scan2))
	testutil.FailErr(t, "stmt3 direct after commit", err)
	if directAfter != scan2+"|pass-ctx-2" {
		t.Fatalf("stmt3 direct after commit = %q, want %q", directAfter, scan2+"|pass-ctx-2")
	}
	listAfter, err := runSQL(ctx, readers, false, "SELECT scan_id FROM scan_runs ORDER BY scan_id")
	testutil.FailErr(t, "stmt4 list after commit", err)
	wantList := scan1 + "\n" + scan2
	if scan2 < scan1 {
		wantList = scan2 + "\n" + scan1
	}
	if listAfter != wantList {
		t.Fatalf("stmt4 list after commit = %q, want %q", listAfter, wantList)
	}
}

// TestOwnerBoundedWorkWithUnrelatedHistory proves that owner-side SQL scoping
// never decodes unrelated project history (even when an unrelated project has
// invalid/contradictory root entries), that direct lookup does not list passes
// or hydrate findings, and that 550 newer foreign scans on the same canonical
// path cannot displace an older authorized scan across direct/list/join.
func TestOwnerBoundedWorkWithUnrelatedHistory(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// Seed an older authorized scan on /repo/shared.
	authScanID := seedCompletedScan(t, ctx, sqlStore, "/repo/shared", "opengrep", "fp-auth-bounded", "rule.auth.bounded")
	testutil.FailErr(t, "insert auth pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-auth-bounded", CanonicalPath: "/repo/shared", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0,
		RequiredRoots: []scanbase.RequiredRoot{{
			RootID: "root-auth", Incarnation: "inc-1", ProjectID: "proj-auth", CanonicalPath: "/repo/shared",
		}},
		StartOrder: 1,
	}))
	bindScanToPass(t, ctx, store, "pass-auth-bounded", "/repo/shared", authScanID, t0)

	// Insert an unrelated project's pass with contradictory incarnations directly
	// in SQLite. If any authorized query ever scanned/decoded unrelated projects
	// (like ListAllPasses), ValidateRequiredRoots would fail closed with
	// ErrCorruptPassRoots.
	_, err := store.ExecContext(ctx, `
		INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order)
		VALUES ('pass-unrelated-corrupt', '/repo/other', '["opengrep"]', 'manual', '2026-12-22T00:00:00Z', '2026-12-22T00:00:00Z',
		        '[{"root_id":"root-bad","incarnation":"inc-1","project_id":"proj-unrelated"},{"root_id":"root-bad","incarnation":"inc-2","project_id":"proj-unrelated"}]', 2)`)
	testutil.FailErr(t, "insert unrelated corrupt pass", err)

	// Seed 550 newer foreign-project scans on the exact same /repo/shared path.
	testutil.FailErr(t, "insert foreign pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-foreign-550", CanonicalPath: "/repo/shared", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(48 * time.Hour),
		RequiredRoots: []scanbase.RequiredRoot{{
			RootID: "root-foreign", Incarnation: "inc-1", ProjectID: "proj-foreign", CanonicalPath: "/repo/shared",
		}},
		StartOrder: 3,
	}))
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin foreign bulk insert", err)
	foreignTS := t0.Add(48 * time.Hour).UTC().Format(time.RFC3339)
	_, err = tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO security_assessments (
			id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
			target_kind, target_paths_json, deleted_paths_json, trigger, created_at
		) VALUES ('pass-foreign-550', '/repo/shared', 'snap-foreign', '["opengrep"]', 1, 'full', '[]', '[]', 'manual', ?)`, foreignTS)
	testutil.FailErr(t, "insert foreign assessment", err)
	for i := 0; i < 550; i++ {
		id := fmt.Sprintf("scan-foreign-%03d", i)
		ts := t0.Add(48*time.Hour + time.Duration(i)*time.Second).UTC().Format(time.RFC3339)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO code_scans (id, canonical_path, categories_json, scanner_id, status, created_at, trigger, completed_at, reuse_key)
			VALUES (?, '/repo/shared', '[]', 'opengrep', 'complete', ?, 'manual', ?, ?)`, id, ts, ts, "rk-"+id)
		testutil.FailErr(t, "insert foreign code_scan", err)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO assessment_scan_bindings (assessment_id, scan_id, created_at)
			VALUES ('pass-foreign-550', ?, ?)`, id, ts)
		testutil.FailErr(t, "insert foreign binding", err)
	}
	testutil.FailErr(t, "commit foreign bulk insert", tx.Commit())

	spy := &countingPassStore{FullPassStore: sqlStore.FullPasses}
	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      spy,
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable:  allPaths,
		ProjectID: "proj-auth", RootID: "root-auth", RootIncarnation: "inc-1", CanonicalPath: "/repo/shared",
	}, "sess-auth")

	// Direct lookup must resolve directly via ResolveScanPass with ZERO
	// calls to PassesForScope or PassDetail, opening and closing one read view.
	direct, err := runSQL(ctx, readers, false, fmt.Sprintf("SELECT scan_id, fingerprint FROM scan_findings WHERE scan_id = '%s'", authScanID))
	testutil.FailErr(t, "direct bounded lookup", err)
	if spy.resolveScanCalls.Load() != 1 || spy.listForScopeCalls.Load() != 0 || spy.passDetailCalls.Load() != 0 {
		t.Fatalf("direct lookup work not bounded: resolve=%d listForScope=%d passDetail=%d",
			spy.resolveScanCalls.Load(), spy.listForScopeCalls.Load(), spy.passDetailCalls.Load())
	}

	unfiltered, err := runSQL(ctx, readers, false, "SELECT scan_id, fingerprint FROM scan_findings")
	testutil.FailErr(t, "unfiltered bounded reader", err)
	joined, err := runSQL(ctx, readers, false, "SELECT r.scan_id, f.fingerprint FROM scan_runs r JOIN scan_findings f ON f.scan_id = r.scan_id")
	testutil.FailErr(t, "joined bounded reader", err)

	want := authScanID + "|fp-auth-bounded"
	if direct != want || unfiltered != want || joined != want {
		t.Fatalf("bounded 550-foreign parity mismatch:\n  direct=%q\n  unfiltered=%q\n  joined=%q\n  want=%q", direct, unfiltered, joined, want)
	}
}

// TestScopedScanTruncationReportsIncompleteEvidence proves that when legitimate
// authorized scans exceed the configured ScopedScanLimit, the SQL statement
// surfaces scoped incomplete evidence (status 3) rather than silently
// presenting a partial list as complete.
func TestScopedScanTruncationReportsIncompleteEvidence(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)

	reqRoots := []scanbase.RequiredRoot{{
		RootID: "root-trunc", Incarnation: "inc-1", ProjectID: "proj-trunc", CanonicalPath: "/repo/trunc",
	}}
	testutil.FailErr(t, "insert trunc pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-trunc", CanonicalPath: "/repo/trunc", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	for i := 1; i <= 3; i++ {
		sid := seedCompletedScan(t, ctx, sqlStore, "/repo/trunc", "opengrep", fmt.Sprintf("fp-trunc-%d", i), "rule.trunc")
		bindScanToPass(t, ctx, store, "pass-trunc", "/repo/trunc", sid, t0)
	}

	// Cap at 2 authorized scans -> must return 2 rows and flag IncompleteEvidence (status 3).
	provTrunc := &scanrecords.Provider{
		Coordinator:     coord,
		Passes:          sqlStore.FullPasses,
		ScopedScanLimit: 2,
	}
	readersTrunc := &recordrelations.Readers{}
	provTrunc.BindRoot(readersTrunc, scanrecords.RootScope{
		Readable:  allPaths,
		ProjectID: "proj-trunc", RootID: "root-trunc", RootIncarnation: "inc-1", CanonicalPath: "/repo/trunc",
	}, "sess-trunc")

	outTrunc, resTrunc, err := recordtest.Query(ctx, readersTrunc, false, "SELECT scan_id FROM scan_runs")
	testutil.FailErr(t, "truncated scan_runs", err)
	linesTrunc := strings.Split(outTrunc, "\n")
	if len(linesTrunc) != 2 {
		t.Fatalf("truncated scan_runs returned %d rows (%q), want 2", len(linesTrunc), outTrunc)
	}
	if !resTrunc.IncompleteEvidence || resTrunc.Status != 3 {
		t.Fatalf("truncated scan_runs result = {IncompleteEvidence:%v Status:%d}, want {true 3}", resTrunc.IncompleteEvidence, resTrunc.Status)
	}

	// Control: cap at 3 (exact fit) -> returns all 3 rows with complete evidence (status 0).
	provFull := &scanrecords.Provider{
		Coordinator:     coord,
		Passes:          sqlStore.FullPasses,
		ScopedScanLimit: 3,
	}
	readersFull := &recordrelations.Readers{}
	provFull.BindRoot(readersFull, scanrecords.RootScope{
		Readable:  allPaths,
		ProjectID: "proj-trunc", RootID: "root-trunc", RootIncarnation: "inc-1", CanonicalPath: "/repo/trunc",
	}, "sess-trunc")

	outFull, resFull, err := recordtest.Query(ctx, readersFull, false, "SELECT scan_id FROM scan_runs")
	testutil.FailErr(t, "complete scan_runs", err)
	linesFull := strings.Split(outFull, "\n")
	if len(linesFull) != 3 {
		t.Fatalf("complete scan_runs returned %d rows (%q), want 3", len(linesFull), outFull)
	}
	if resFull.IncompleteEvidence || resFull.Status != 0 {
		t.Fatalf("complete scan_runs result = {IncompleteEvidence:%v Status:%d}, want {false 0}", resFull.IncompleteEvidence, resFull.Status)
	}
}

// A listing or lookup of scans reads beside a write, and after the store refused
// further writes.
func TestScopedScansAreReadWithoutTheWriter(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan_reads.db")
	sqlStore := scanbase.NewSQLStore(store)
	t0 := time.Date(2026, 12, 22, 5, 0, 0, 0, time.UTC)
	held := seedCompletedScan(t, ctx, sqlStore, "/repo/reads", "opengrep", "fp-held", "rule.reads")
	outside := seedCompletedScan(t, ctx, sqlStore, "/repo/reads", "opengrep", "fp-outside", "rule.reads")
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-reads", CanonicalPath: "/repo/reads", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, StartOrder: 1,
		RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-r", Incarnation: "inc-1", ProjectID: "proj-r", CanonicalPath: "/repo/reads"}},
	}))
	bindScanToPass(t, ctx, store, "pass-reads", "/repo/reads", held, t0)
	want := map[string]string{held: "pass-reads", outside: ""}

	readAll := func(ctx context.Context, when string) {
		t.Helper()
		scans, _, err := sqlStore.FullPasses.ListScopedScans(ctx, "proj-r", "root-r", "inc-1", "/repo/reads", 10, false)
		testutil.FailErr(t, "list scans "+when, err)
		listed := map[string]string{}
		for _, scan := range scans {
			listed[scan.ID] = scan.AssessmentID
		}
		if !maps.Equal(listed, want) {
			t.Fatalf("scans %s = %v, want %v", when, listed, want)
		}
		for scanID, passID := range want {
			got, visible, err := sqlStore.FullPasses.ResolveScanPassForScope(ctx, "proj-r", "root-r", "inc-1", "/repo/reads", scanID)
			testutil.FailErr(t, "look up a scan "+when, err)
			if !visible || got != passID {
				t.Fatalf("pass of %s %s = (%q, %v), want (%q, true)", scanID, when, got, visible, passID)
			}
		}
	}

	write, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "open a write", err)
	defer func() { _ = write.Rollback() }()
	// A read that queues behind the write would wait for ever; end it with the reason.
	reads, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	waitedBefore := store.Stats().Writer.WaitCount
	go func() {
		for reads.Err() == nil {
			if store.Stats().Writer.WaitCount > waitedBefore {
				stop(errors.New("a read waits for the writer"))
			}
			time.Sleep(time.Millisecond)
		}
	}()
	readAll(reads, "during a write")
	testutil.FailErr(t, "end the write", write.Rollback())
	stop(nil)

	_, err = store.ExecContext(ctx, "PRAGMA foreign_keys=OFF; INSERT INTO project_roots(id,project_id,path,label,added_at) VALUES('broken','missing','/missing','missing','2026-01-01T00:00:00.000000000Z'); PRAGMA foreign_keys=ON")
	testutil.FailErr(t, "damage the store", err)
	if err := db.AuditIntegrity(ctx, store); !errors.Is(err, db.ErrStoreIncompatible) || store.Failure() == nil {
		t.Fatalf("audit = %v, recorded failure = %v, want a recorded failure", err, store.Failure())
	}
	readAll(ctx, "after a store failure")
}

// TestResolveScanPassForScopeBoundedWorkStructuredMetrics proves via real
// SQLite runtime counters (DBStatusCacheHit + DBStatusCacheMiss page accesses
// and SetStatementProgress 1000-VM-step ticks — never elapsed time or EXPLAIN
// prose) that ResolveScanPassForScope drives lookups from the indexed scan_id
// tables and does not scan unrelated security_full_passes history as unrelated
// passes grow from 10 to 2,010 rows.
func TestResolveScanPassForScopeBoundedWorkStructuredMetrics(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "bounded_work.db")
	initStore := testdbfixture.OpenPath(t, dbPath)
	testutil.FailErr(t, "close init db", initStore.Close())

	rawDB, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open raw sqlite", err)
	rawDB.SetMaxOpenConns(1)
	rawDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = rawDB.Close() })

	sqlStore := scanbase.NewSQLStore(rawDB)
	t0 := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)

	authScanID := seedCompletedScan(t, ctx, sqlStore, "/repo/bounded", "opengrep", "fp-bounded-metrics", "rule.bounded")
	testutil.FailErr(t, "insert auth pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-auth-metrics", CanonicalPath: "/repo/bounded", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0,
		RequiredRoots: []scanbase.RequiredRoot{{
			RootID: "root-auth-m", Incarnation: "inc-1", ProjectID: "proj-auth-m", CanonicalPath: "/repo/bounded",
		}},
		StartOrder: 1,
	}))
	bindScanToPass(t, ctx, rawDB, "pass-auth-metrics", "/repo/bounded", authScanID, t0)

	seedUnrelatedPasses := func(start, count int) {
		tx, bErr := rawDB.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin unrelated passes", bErr)
		for i := start; i < start+count; i++ {
			id := fmt.Sprintf("pass-unrelated-%05d", i)
			ts := t0.Add(time.Duration(i+1) * time.Second).UTC().Format(time.RFC3339)
			rootsJSON := fmt.Sprintf(`[{"root_id":"root-unrel-%05d","incarnation":"inc-1","project_id":"proj-unrel-%05d","canonical_path":"/repo/unrelated/%05d"}]`, i, i, i)
			_, eErr := tx.ExecContext(ctx, `
				INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order)
				VALUES (?, '/repo/unrelated', '["opengrep"]', 'manual', ?, ?, ?, ?)`,
				id, ts, ts, rootsJSON, i+10)
			testutil.FailErr(t, "insert unrelated pass", eErr)
		}
		testutil.FailErr(t, "commit unrelated passes", tx.Commit())
	}

	measure := func(fn func()) (pageAccesses int, vmTicks int64) {
		var ticks atomic.Int64
		conn, cErr := rawDB.Conn(ctx)
		testutil.FailErr(t, "acquire conn pre", cErr)
		testutil.FailErr(t, "arm counters", conn.Raw(func(dc any) error {
			st := dc.(sqlite.DBStatus)
			if _, _, err := st.Status(sqlite.DBStatusCacheHit, true); err != nil {
				return err
			}
			if _, _, err := st.Status(sqlite.DBStatusCacheMiss, true); err != nil {
				return err
			}
			dc.(interface{ SetStatementProgress(func() bool) }).SetStatementProgress(func() bool {
				ticks.Add(1)
				return false
			})
			return nil
		}))
		testutil.FailErr(t, "release conn pre", conn.Close())

		fn()

		conn, cErr = rawDB.Conn(ctx)
		testutil.FailErr(t, "acquire conn post", cErr)
		testutil.FailErr(t, "read counters", conn.Raw(func(dc any) error {
			dc.(interface{ SetStatementProgress(func() bool) }).SetStatementProgress(nil)
			st := dc.(sqlite.DBStatus)
			hits, _, err := st.Status(sqlite.DBStatusCacheHit, true)
			if err != nil {
				return err
			}
			misses, _, err := st.Status(sqlite.DBStatusCacheMiss, true)
			if err != nil {
				return err
			}
			pageAccesses = hits + misses
			return nil
		}))
		testutil.FailErr(t, "release conn post", conn.Close())
		return pageAccesses, ticks.Load()
	}

	// Small history: 10 unrelated passes.
	seedUnrelatedPasses(0, 10)
	pagesSmall, ticksSmall := measure(func() {
		pid, ok, rErr := sqlStore.FullPasses.ResolveScanPassForScope(ctx, "proj-auth-m", "root-auth-m", "inc-1", "/repo/bounded", authScanID)
		testutil.FailErr(t, "resolve small", rErr)
		if !ok || pid != "pass-auth-metrics" {
			t.Fatalf("resolve small = (%q, %v), want (pass-auth-metrics, true)", pid, ok)
		}
	})

	// Large history: grow unrelated security_full_passes by 2,000 rows (2,010 total).
	seedUnrelatedPasses(10, 2000)
	pagesLarge, ticksLarge := measure(func() {
		pid, ok, rErr := sqlStore.FullPasses.ResolveScanPassForScope(ctx, "proj-auth-m", "root-auth-m", "inc-1", "/repo/bounded", authScanID)
		testutil.FailErr(t, "resolve large", rErr)
		if !ok || pid != "pass-auth-metrics" {
			t.Fatalf("resolve large = (%q, %v), want (pass-auth-metrics, true)", pid, ok)
		}
	})

	if ticksSmall != 0 || ticksLarge != 0 {
		t.Fatalf("ResolveScanPassForScope exceeded 1000-VM-step threshold: small=%d large=%d", ticksSmall, ticksLarge)
	}
	if delta := pagesLarge - pagesSmall; delta > 10 {
		t.Fatalf("ResolveScanPassForScope page accesses grew linearly with unrelated passes: small=%d large=%d delta=%d", pagesSmall, pagesLarge, delta)
	}

	// Positive control: prove our SQLite instrumentation fires decisively on a
	// full scan over the exact same 2,010-row security_full_passes table.
	controlPages, controlTicks := measure(func() {
		var n int
		qErr := rawDB.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM security_full_passes p
			WHERE EXISTS (
				SELECT 1 FROM json_each(p.required_roots_json) je
				WHERE json_extract(je.value, '$.project_id') = 'proj-auth-m'
			)`).Scan(&n)
		testutil.FailErr(t, "full-scan control", qErr)
		if n != 1 {
			t.Fatalf("full-scan control count = %d, want 1", n)
		}
	})
	if controlPages < 50 || controlTicks < 10 {
		t.Fatalf("instrumentation control did not observe full-table scan: pages=%d ticks=%d", controlPages, controlTicks)
	}
}

// TestPrunedScanPreservesDetailPrunedAtInListSingleAndTotals verifies against
// the real SQLite scan store that pruning scan_detail makes detail_pruned_at
// visible in both list and single scan_runs reads, and keeps scan_totals
// incomplete with not_retained while preserving finding counts.
func TestPrunedScanPreservesDetailPrunedAtInListSingleAndTotals(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)

	scanID := seedCompletedScan(t, ctx, sqlStore, "/repo/prune", "opengrep", "fp-prune", "rule.prune")
	reqRoots := []scanbase.RequiredRoot{{
		RootID: "root-prune", Incarnation: "inc-1", ProjectID: "proj-prune", CanonicalPath: "/repo/prune",
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-prune", CanonicalPath: "/repo/prune", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	bindScanToPass(t, ctx, store, "pass-prune", "/repo/prune", scanID, t0)

	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      sqlStore.FullPasses,
	}
	scope := scanrecords.RootScope{
		ProjectID:       "proj-prune",
		RootID:          "root-prune",
		RootIncarnation: "inc-1",
		CanonicalPath:   "/repo/prune",
		Audience:        "coordinator",
		Readable:        allPaths,
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scope, "sess-prune")

	// Before pruning: detail_pruned_at is NULL in list and single, and scan_totals is complete.
	listBefore, _, err := readers.ScanRuns(ctx, recordrelations.Request{})
	testutil.FailErr(t, "list scan_runs before prune", err)
	if len(listBefore) != 1 || listBefore[0].DetailPrunedAt != nil {
		t.Fatalf("list scan_runs before prune = %+v, want 1 row with nil DetailPrunedAt", listBefore)
	}
	singleBefore, _, err := readers.ScanRuns(ctx, recordrelations.Request{Equal: map[string]any{"scan_id": scanID}})
	testutil.FailErr(t, "single scan_runs before prune", err)
	if len(singleBefore) != 1 || singleBefore[0].DetailPrunedAt != nil {
		t.Fatalf("single scan_runs before prune = %+v, want 1 row with nil DetailPrunedAt", singleBefore)
	}
	totalsBefore, gapsBefore, err := readers.ScanTotals(ctx, recordrelations.Request{Equal: map[string]any{"scan_id": scanID}})
	testutil.FailErr(t, "scan_totals before prune", err)
	var beforeSum int64
	for _, row := range totalsBefore {
		beforeSum += row.FindingCount
		if row.ScopeComplete != 1 {
			t.Fatalf("scan_totals before prune row = %+v, want ScopeComplete=1", row)
		}
	}
	if beforeSum != 1 || len(gapsBefore) != 0 {
		t.Fatalf("scan_totals before prune sum=%d gaps=%+v, want sum=1 with no gaps", beforeSum, gapsBefore)
	}

	// Perform the real scan_detail prune in SQLite.
	prunedAt := t0.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	_, err = store.ExecContext(ctx, `UPDATE code_scans SET result_json=NULL,ingest_json=NULL,guidance_json=NULL,source_snapshot_id='' WHERE id=?`, scanID)
	testutil.FailErr(t, "clear scan detail columns", err)
	_, err = store.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id=?`, scanID)
	testutil.FailErr(t, "delete finding set", err)
	_, err = store.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail',?,'proj-prune',?,'retention_policy')`, scanID, prunedAt)
	testutil.FailErr(t, "insert pruned marker", err)

	// After pruning: BOTH list and single scan_runs show detail_pruned_at.
	listAfter, _, err := readers.ScanRuns(ctx, recordrelations.Request{})
	testutil.FailErr(t, "list scan_runs after prune", err)
	if len(listAfter) != 1 || listAfter[0].DetailPrunedAt == nil || *listAfter[0].DetailPrunedAt != prunedAt {
		t.Fatalf("list scan_runs after prune = %+v, want DetailPrunedAt=%q", listAfter, prunedAt)
	}
	singleAfter, _, err := readers.ScanRuns(ctx, recordrelations.Request{Equal: map[string]any{"scan_id": scanID}})
	testutil.FailErr(t, "single scan_runs after prune", err)
	if len(singleAfter) != 1 || singleAfter[0].DetailPrunedAt == nil || *singleAfter[0].DetailPrunedAt != prunedAt {
		t.Fatalf("single scan_runs after prune = %+v, want DetailPrunedAt=%q", singleAfter, prunedAt)
	}
	// After pruning: scan_totals keeps the count, marks scope_complete=0, and reports not_retained.
	totalsAfter, gapsAfter, err := readers.ScanTotals(ctx, recordrelations.Request{Equal: map[string]any{"scan_id": scanID}})
	testutil.FailErr(t, "scan_totals after prune", err)
	var afterSum int64
	for _, row := range totalsAfter {
		afterSum += row.FindingCount
		if row.ScopeComplete != 0 {
			t.Fatalf("scan_totals after prune row = %+v, want ScopeComplete=0", row)
		}
	}
	if afterSum != 1 {
		t.Fatalf("scan_totals after prune sum=%d, want 1 (rows=%+v)", afterSum, totalsAfter)
	}
	hasNotRetained := false
	for _, g := range gapsAfter {
		if g.Reason == recordrelations.ReasonNotRetained {
			hasNotRetained = true
		}
	}
	if !hasNotRetained {
		t.Fatalf("scan_totals after prune gaps = %+v, want not_retained", gapsAfter)
	}
}

// TestScanRunsStartedAtIsNullUntilStarted verifies that scan_runs.started_at
// is NULL for a queued scan that has not started, rather than copied from created_at.
func TestScanRunsStartedAtIsNullUntilStarted(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)

	startedID := seedCompletedScan(t, ctx, sqlStore, "/repo/started", "opengrep", "fp-started", "rule.started")
	startedTS := t0.Add(time.Minute).UTC().Format(time.RFC3339)
	_, err := store.ExecContext(ctx, `UPDATE code_scans SET started_at = ? WHERE id = ?`, startedTS, startedID)
	testutil.FailErr(t, "set started_at", err)
	pendingID := "scan-pending-unstarted"
	testutil.FailErr(t, "insert pending scan", sqlStore.Runs.Insert(ctx, api.CodeScan{
		ScanSource:    api.ScanSource{SourceSnapshotID: "snap-pending", SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope)},
		ID:            pendingID,
		AssessmentID:  "assess-pending",
		CanonicalPath: "/repo/started",
		ScannerID:     "opengrep",
		Categories:    []api.ScanCategory{api.ScanCategorySAST},
		Status:        api.CodeScanStatusPending,
		Trigger:       api.ScanTriggerManual,
		TargetKind:    api.ScanTargetFull,
		ExecutionManifest: &api.ScanExecutionManifest{
			SchemaVersion:         "v1",
			ScannerID:             "opengrep",
			Engine:                "test",
			Driver:                "test",
			ScopeKind:             string(scancatalog.ScopeSourceDriver),
			DefinitionFingerprint: strings.Repeat("a", 64),
			FingerprintScheme:     api.ScanFingerprintScheme,
		},
		ExecutionFingerprint: strings.Repeat("c", 64),
		FingerprintScheme:    api.ScanFingerprintScheme,
		CreatedAt:            t0,
	}, nil, ""))

	reqRoots := []scanbase.RequiredRoot{{
		RootID: "root-started", Incarnation: "inc-1", ProjectID: "proj-started", CanonicalPath: "/repo/started",
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-started", CanonicalPath: "/repo/started", Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	bindScanToPass(t, ctx, store, "pass-started", "/repo/started", startedID, t0)
	bindScanToPass(t, ctx, store, "pass-started", "/repo/started", pendingID, t0)

	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      sqlStore.FullPasses,
	}
	scope := scanrecords.RootScope{
		ProjectID:       "proj-started",
		RootID:          "root-started",
		RootIncarnation: "inc-1",
		CanonicalPath:   "/repo/started",
		Audience:        "coordinator",
		Readable:        allPaths,
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scope, "sess-started")

	rows, _, err := readers.ScanRuns(ctx, recordrelations.Request{})
	testutil.FailErr(t, "list scan_runs", err)
	byID := map[string]recordrelations.ScanRunsRow{}
	for _, r := range rows {
		byID[r.ScanId] = r
	}
	if byID[pendingID].StartedAt != nil {
		t.Fatalf("pending scan StartedAt = %v, want nil", *byID[pendingID].StartedAt)
	}
	if byID[pendingID].CreatedAt == nil || *byID[pendingID].CreatedAt == "" {
		t.Fatalf("pending scan CreatedAt = %v, want non-empty timestamp", byID[pendingID].CreatedAt)
	}
	if byID[startedID].StartedAt == nil || *byID[startedID].StartedAt != startedTS {
		t.Fatalf("started scan StartedAt = %v, want %q", byID[startedID].StartedAt, startedTS)
	}
}

// TestScanGroupsMixedDismissedDispositionsReportsMixed verifies that a group
// whose dismissed findings carry different dispositions reports "mixed" (in
// either finding order) rather than picking one disposition by string max,
// while a group with uniform dispositions reports that shared disposition.
func TestScanGroupsMixedDismissedDispositionsReportsMixed(t *testing.T) {
	makeFinding := func(ruleID, fp string, disp api.FindingDisposition) api.SecurityFinding {
		return api.SecurityFinding{
			RuleID:       ruleID,
			Level:        api.FindingLevelHigh,
			Message:      "finding " + fp,
			Fingerprints: api.SecurityFindingFingerprints{Primary: fp},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "a.go", StartLine: 1}},
			Properties: &api.SecurityFindingProperties{
				Lycaon: &api.SecurityFindingLycaonProperties{
					Disposition: disp,
				},
			},
		}
	}

	// Mixed dispositions in both orders produce "mixed".
	for _, tc := range []struct {
		name     string
		findings []api.SecurityFinding
		want     string
	}{
		{
			name: "accepted_risk then fp",
			findings: []api.SecurityFinding{
				makeFinding("rule.mixed", "fp-1", api.FindingDispositionAcceptedRisk),
				makeFinding("rule.mixed", "fp-2", api.FindingDispositionFP),
			},
			want: scanfindings.GroupStateMixed,
		},
		{
			name: "fp then accepted_risk",
			findings: []api.SecurityFinding{
				makeFinding("rule.mixed", "fp-1", api.FindingDispositionFP),
				makeFinding("rule.mixed", "fp-2", api.FindingDispositionAcceptedRisk),
			},
			want: scanfindings.GroupStateMixed,
		},
		{
			name: "uniform accepted_risk",
			findings: []api.SecurityFinding{
				makeFinding("rule.uniform", "fp-3", api.FindingDispositionAcceptedRisk),
				makeFinding("rule.uniform", "fp-4", api.FindingDispositionAcceptedRisk),
			},
			want: string(api.FindingDispositionAcceptedRisk),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, sqlStore, coord := openRealScanRecordsStore(t)
			t0 := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
			scanID := "scan-disp-" + tc.findings[0].Fingerprints.Primary
			testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, api.CodeScan{
				ScanSource:    api.ScanSource{SourceSnapshotID: "snap-disp", SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope)},
				ID:            scanID,
				AssessmentID:  "assess-disp",
				CanonicalPath: "/repo/disp",
				ScannerID:     "opengrep",
				Categories:    []api.ScanCategory{api.ScanCategorySAST},
				Status:        api.CodeScanStatusPending,
				Trigger:       api.ScanTriggerManual,
				TargetKind:    api.ScanTargetFull,
				ExecutionManifest: &api.ScanExecutionManifest{
					SchemaVersion:         "v1",
					ScannerID:             "opengrep",
					Engine:                "test",
					Driver:                "test",
					ScopeKind:             string(scancatalog.ScopeSourceDriver),
					DefinitionFingerprint: strings.Repeat("a", 64),
					FingerprintScheme:     api.ScanFingerprintScheme,
				},
				ExecutionFingerprint: strings.Repeat("d", 64),
				FingerprintScheme:    api.ScanFingerprintScheme,
				CreatedAt:            t0,
			}, nil, ""))
			claimed, err := sqlStore.Runs.ClaimNext(ctx)
			testutil.FailErr(t, "claim scan", err)
			won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
				FindingsCount: len(tc.findings),
				Findings:      tc.findings,
			})
			testutil.FailErr(t, "complete scan", err)
			if !won {
				t.Fatal("MarkComplete lost")
			}
			reqRoots := []scanbase.RequiredRoot{{
				RootID: "root-disp", Incarnation: "inc-1", ProjectID: "proj-disp", CanonicalPath: "/repo/disp",
			}}
			testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
				ID: "pass-disp", CanonicalPath: "/repo/disp", Scanners: []string{"opengrep"},
				Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
			}))
			bindScanToPass(t, ctx, store, "pass-disp", "/repo/disp", scanID, t0)

			prov := &scanrecords.Provider{
				Coordinator: coord,
				Passes:      sqlStore.FullPasses,
			}
			scope := scanrecords.RootScope{
				ProjectID:       "proj-disp",
				RootID:          "root-disp",
				RootIncarnation: "inc-1",
				CanonicalPath:   "/repo/disp",
				Audience:        "coordinator",
				Readable:        allPaths,
			}
			readers := &recordrelations.Readers{}
			prov.BindRoot(readers, scope, "sess-disp")

			rows, _, err := readers.ScanGroups(ctx, recordrelations.Request{Equal: map[string]any{"scan_id": scanID}})
			testutil.FailErr(t, "read scan_groups", err)
			if len(rows) != 1 {
				t.Fatalf("scan_groups rows = %+v, want 1 group", rows)
			}
			if rows[0].State != tc.want {
				t.Fatalf("scan_groups state = %q, want %q", rows[0].State, tc.want)
			}
		})
	}
}

func TestRealScanRunsAllStates(t *testing.T) {
	ctx := context.Background()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	canonicalPath := filepath.Join(t.TempDir(), "all-states-root")
	baseTime := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

	insertScan := func(id, scanner, snapshotID string) {
		t.Helper()
		rec := api.CodeScan{
			ID:               id,
			AssessmentID:     "assess-" + id,
			CanonicalPath:    canonicalPath,
			SourceSnapshotID: snapshotID,
			ScannerID:        scanner,
			Categories:       []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
			Status:           api.CodeScanStatusPending,
			Trigger:          api.ScanTriggerManual,
			TargetKind:       api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion:         "v1",
				ScannerID:             scanner,
				Engine:                "test",
				Driver:                "test",
				ScopeKind:             string(scancatalog.ScopeSourceDriver),
				DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme:     api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64),
			FingerprintScheme:    api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact",
			SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
			CreatedAt:            baseTime,
		}
		testutil.FailErr(t, "insert "+id, sqlStore.Runs.Insert(ctx, rec, nil, ""))
	}

	// 1. complete
	insertScan("scan-1-complete", "opengrep", "snap-1")
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim complete", err)
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{})
	testutil.FailErr(t, "mark complete", err)
	if !won {
		t.Fatal("MarkComplete lost")
	}

	// 2. failed
	insertScan("scan-2-failed", "opengrep", "snap-2")
	claimed, err = sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim failed", err)
	won, err = sqlStore.Runs.FinalizeFailure(ctx, claimed, api.CodeScanStatusFailed, "SCAN_FAILED", "boom")
	testutil.FailErr(t, "finalize failed", err)
	if !won {
		t.Fatal("FinalizeFailure(failed) lost")
	}

	// 3. timed_out
	insertScan("scan-3-timed-out", "opengrep", "snap-3")
	claimed, err = sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim timed_out", err)
	won, err = sqlStore.Runs.FinalizeFailure(ctx, claimed, api.CodeScanStatusTimedOut, "SCAN_TIMEOUT", "timeout")
	testutil.FailErr(t, "finalize timed_out", err)
	if !won {
		t.Fatal("FinalizeFailure(timed_out) lost")
	}

	// 4. canceled
	insertScan("scan-4-canceled", "opengrep", "snap-4")
	claimed, err = sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim canceled", err)
	won, err = sqlStore.Runs.FinalizeFailure(ctx, claimed, api.CodeScanStatusCanceled, "SCAN_CANCELED", "canceled")
	testutil.FailErr(t, "finalize canceled", err)
	if !won {
		t.Fatal("FinalizeFailure(canceled) lost")
	}

	// 5. superseded (must share canonical_path, scanner_id, reuse_key, source_snapshot_id with scan-1-complete)
	insertScan("scan-5-superseded", "opengrep", "snap-1")
	won, err = sqlStore.Runs.MarkPendingSuperseded(ctx, "scan-5-superseded", "scan-1-complete")
	testutil.FailErr(t, "mark superseded", err)
	if !won {
		t.Fatal("MarkPendingSuperseded lost")
	}

	// 6. running (claimed, no coverage_status yet)
	insertScan("scan-6-running", "opengrep", "snap-6")
	claimed, err = sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim running", err)
	if claimed == nil || claimed.ID != "scan-6-running" {
		t.Fatalf("claimed running = %+v, want scan-6-running", claimed)
	}

	// 7. pending (unclaimed, no coverage_status yet)
	insertScan("scan-7-pending", "opengrep", "snap-7")

	reqRoots := []scanbase.RequiredRoot{{
		RootID: "root-all-states", Incarnation: "inc-1", ProjectID: "proj-all-states", CanonicalPath: canonicalPath,
	}}
	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-all-states", CanonicalPath: canonicalPath, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: baseTime, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	for _, id := range []string{
		"scan-1-complete",
		"scan-2-failed",
		"scan-3-timed-out",
		"scan-4-canceled",
		"scan-5-superseded",
		"scan-6-running",
		"scan-7-pending",
	} {
		bindScanToPass(t, ctx, store, "pass-all-states", canonicalPath, id, baseTime)
	}

	provider := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      sqlStore.FullPasses,
	}
	readers := &recordrelations.Readers{}
	provider.BindRoot(readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-all-states",
		RootID:          "root-all-states",
		RootIncarnation: "inc-1",
		CanonicalPath:   canonicalPath,
	}, "sess-all-states")

	allRows, err := runSQL(ctx, readers, false, "SELECT * FROM scan_runs")
	testutil.FailErr(t, "SELECT * FROM scan_runs", err)
	if got := len(strings.Split(allRows, "\n")); got != 7 {
		t.Fatalf("SELECT * FROM scan_runs returned %d rows, want 7:\n%s", got, allRows)
	}

	got, err := runSQL(ctx, readers, false, "SELECT scan_id, state, COALESCE(coverage_state, '<null>') FROM scan_runs ORDER BY scan_id")
	testutil.FailErr(t, "SELECT scan_runs state/coverage", err)
	want := strings.Join([]string{
		"scan-1-complete|complete|complete",
		"scan-2-failed|failed|unavailable",
		"scan-3-timed-out|timed_out|unavailable",
		"scan-4-canceled|canceled|unavailable",
		"scan-5-superseded|superseded|unavailable",
		"scan-6-running|running|<null>",
		"scan-7-pending|pending|<null>",
	}, "\n")
	if got != want {
		t.Fatalf("scan_runs states/coverage =\n%s\nwant:\n%s", got, want)
	}
}

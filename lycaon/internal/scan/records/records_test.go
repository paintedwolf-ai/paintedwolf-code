package records_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"modernc.org/sqlite"
)

type stubCoordinator struct {
	scanbase.ScanCoordinator
	scans       map[string]api.CodeScan
	compareResp map[string]*scanbase.Comparison
	compareErr  map[string]error
	prevByID    map[string]*api.CodeScan
}

func (s *stubCoordinator) List(_ context.Context, paths []string, _ int) ([]api.CodeScan, error) {
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	var out []api.CodeScan
	for _, sc := range s.scans {
		if len(want) == 0 || want[sc.CanonicalPath] {
			out = append(out, sc)
		}
	}
	return out, nil
}

func (s *stubCoordinator) Get(_ context.Context, id string) (*api.CodeScan, error) {
	sc, ok := s.scans[id]
	if !ok {
		return nil, nil
	}
	cp := sc
	return &cp, nil
}

func (s *stubCoordinator) Summary(ctx context.Context, id string) (*api.CodeScan, error) {
	return s.Get(ctx, id)
}

func (s *stubCoordinator) PreviousComplete(_ context.Context, scan api.CodeScan) (*api.CodeScan, error) {
	return s.prevByID[scan.ID], nil
}

func (s *stubCoordinator) Compare(_ context.Context, oldID, newID string) (*scanbase.Comparison, error) {
	key := oldID + "->" + newID
	if err := s.compareErr[key]; err != nil {
		return nil, err
	}
	if resp := s.compareResp[key]; resp != nil {
		return resp, nil
	}
	return &scanbase.Comparison{}, nil
}

type stubPassStore struct {
	passes    []scanrecords.PassRecord
	fullPass  map[string]*scanbase.FullPass
	rootScope map[string][]scanrecords.PassRecord
}

func (s *stubPassStore) ListPassesForRoot(_ context.Context, rootID string) ([]scanrecords.PassRecord, error) {
	if s.rootScope != nil {
		return s.rootScope[rootID], nil
	}
	var out []scanrecords.PassRecord
	for _, p := range s.passes {
		for _, rr := range p.RequiredRoots {
			if rr.RootID == rootID {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

func (s *stubPassStore) ListAllPasses(_ context.Context) ([]scanrecords.PassRecord, error) {
	return s.passes, nil
}

func (s *stubPassStore) FullPass(_ context.Context, passID string) (*scanbase.FullPass, error) {
	return s.fullPass[passID], nil
}

type stubAccounting struct {
	preview        scanrecords.AccountingPreview
	err            error
	reads          int
	writes         int
	lastRootFilter string
}

func (s *stubAccounting) PreviewAccounting(_ context.Context, _, rootCanonicalPath string, _ scanfindings.SetAside, _ string) (scanrecords.AccountingPreview, error) {
	s.reads++
	s.lastRootFilter = rootCanonicalPath
	return s.preview, s.err
}

func openScanSQL(t *testing.T, readers *recordrelations.Readers, recordsOnly bool) (*recordsql.Module, *sql.Conn) {
	t.Helper()
	ctx := t.Context()
	d := sqlite.NewPrivateDriver()
	m, err := recordsql.Register(d)
	testutil.FailErr(t, "register", err)
	testutil.FailErr(t, "bind", m.Bind("main", readers))
	db, c, err := sqlconn.Open(ctx, d, ":memory:")
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = c.Close(); _ = db.Close(); d.ReleasePrivateModules() })
	var objects []schema.Object
	if recordsOnly {
		objects, err = schema.Records()
	} else {
		objects, err = schema.Objects()
	}
	testutil.FailErr(t, "schema objects", err)
	for _, o := range objects {
		if o.Kind == schema.Record {
			_, err := c.ExecContext(ctx, o.PhysicalSQL())
			testutil.FailErr(t, "declare "+o.Name, err)
		}
	}
	return m, c
}

func TestScanRelationsParityAndCodedErrors(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	completed := now.Add(time.Minute)
	finding := api.SecurityFinding{
		RuleID:  "go.sec.sql",
		Level:   api.FindingLevelHigh,
		Message: "unsanitized query",
		Locations: []api.SecurityFindingLocation{{
			URI: "pkg/db.go", StartLine: 42, StartColumn: 7, EndLine: 42, EndColumn: 25,
		}},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep", Name: "opengrep"},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{
				Kind:        api.FindingKindSAST,
				HintCode:    "SQLI",
				Disposition: api.FindingDispositionOpen,
			},
		},
	}
	s1 := api.CodeScan{
		ID:                "scan-1",
		AssessmentID:      "pass-1",
		CanonicalPath:     "/repo/a",
		ScannerID:         "opengrep",
		Status:            api.CodeScanStatusComplete,
		CoverageStatus:    api.ScanCoverageComplete,
		FingerprintScheme: "v1",
		SourceSnapshotID:  "snap-1",
		FindingsCount:     1,
		FindingsByLevel:   map[string]int{"high": 1},
		Findings:          []api.SecurityFinding{finding},
		Warnings:          []api.ScanWarning{{Kind: api.ScanWarningRuleParseError, File: "pkg/db.go", StartLine: 10, StartColumn: 2, Construct: "sql", RuleID: "go.sec.sql", Message: "partial parse"}},
		CreatedAt:         now,
		StartedAt:         &now,
		CompletedAt:       &completed,
	}
	s2 := s1
	s2.ID = "scan-2"
	s2.AssessmentID = "pass-2"
	s2.SourceSnapshotID = "snap-2"
	sRunning := s1
	sRunning.ID = "scan-running"
	sRunning.Status = api.CodeScanStatusRunning

	coord := &stubCoordinator{
		scans:    map[string]api.CodeScan{"scan-1": s1, "scan-2": s2, "scan-running": sRunning},
		prevByID: map[string]*api.CodeScan{"scan-2": &s1},
		compareResp: map[string]*scanbase.Comparison{
			"scan-1->scan-2": {NewFindings: []api.SecurityFinding{finding}},
		},
		compareErr: map[string]error{
			"scan-1->scan-running": &scanbase.CompareReject{Code: scanbase.CompareRejectNotComplete},
		},
	}
	passes := &stubPassStore{
		passes: []scanrecords.PassRecord{
			{PassID: "pass-1", StartedAt: "2026-12-22T00:00:00Z", RequiredRoots: []scanrecords.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1"}}, State: "settled", Complete: true},
			{PassID: "pass-2", StartedAt: "2026-12-22T00:05:00Z", RequiredRoots: []scanrecords.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1"}}, State: "running", Complete: false},
		},
	}
	acct := &stubAccounting{
		preview: scanrecords.AccountingPreview{
			PassID:            "pass-1",
			InventoryRevision: "rev-1",
			WorkflowRevision:  "wf-1",
			ScopeComplete:     true,
			Rows:              []scanrecords.AccountingRow{{GroupID: "g1", Status: "unaccounted", Selected: true}},
		},
	}
	prov := &scanrecords.Provider{
		Coordinator: coord,
		Passes:      passes,
		Accounting:  acct,
		ArtifactDigest: func(rootID, path string) string {
			return rootID + ":" + path + ":sha256"
		},
	}
	scope := scanrecords.RootScope{RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: "/repo/a", Audience: "coord"}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scope, "sess-1")

	m, c := openScanSQL(t, readers, false)
	ctx := t.Context()

	// 1. scan_findings carries historical root_id, artifact_digest, scan_revision, start_column, end_column.
	m.Begin(ctx)
	var fp, rootID, digest, rev string
	var startCol, endCol int64
	err := c.QueryRowContext(ctx, "SELECT fingerprint, root_id, artifact_digest, scan_revision, start_column, end_column FROM scan_findings WHERE scan_id = 'scan-1'").Scan(&fp, &rootID, &digest, &rev, &startCol, &endCol)
	testutil.FailErr(t, "scan_findings", err)
	if fp != "fp-1" || rootID != "root-a" || digest != "root-a:pkg/db.go:sha256" || rev != "snap-1" || startCol != 7 || endCol != 25 {
		t.Fatalf("scan_findings mismatch: fp=%q root=%q digest=%q rev=%q cols=%d..%d", fp, rootID, digest, rev, startCol, endCol)
	}
	m.End()

	// 2. scan_comparison with NULL old_scan_id resolves default baseline scan-1.
	m.Begin(ctx)
	var changeKind, baseline, proofDigest string
	var scopeComplete, withheld, isSubtotal int64
	err = c.QueryRowContext(ctx, "SELECT change_kind, baseline_scan_id, scope_complete, withheld, is_subtotal, proof_digest FROM scan_comparison('scan-2', NULL)").Scan(&changeKind, &baseline, &scopeComplete, &withheld, &isSubtotal, &proofDigest)
	testutil.FailErr(t, "scan_comparison default baseline", err)
	if changeKind != "new" || baseline != "scan-1" || scopeComplete != 1 || withheld != 0 || isSubtotal != 0 || proofDigest == "" {
		t.Fatalf("scan_comparison mismatch: kind=%q baseline=%q complete=%d withheld=%d sub=%d digest=%q", changeKind, baseline, scopeComplete, withheld, isSubtotal, proofDigest)
	}
	m.End()

	// 3. Pass identity: P1 complete, P2 running -> current_assessment = pass-1, latest_attempt = pass-2.
	m.Begin(ctx)
	var curID, latID string
	testutil.FailErr(t, "current assessment", c.QueryRowContext(ctx, "SELECT pass_id FROM scan_current_assessment()").Scan(&curID))
	testutil.FailErr(t, "latest attempt", c.QueryRowContext(ctx, "SELECT pass_id FROM scan_latest_attempt()").Scan(&latID))
	if curID != "pass-1" || latID != "pass-2" {
		t.Fatalf("pass identity: current=%q latest=%q, want pass-1 / pass-2", curID, latID)
	}
	m.End()

	// 4. scan_accounting resolves root scope before computing rows, is pure read-only,
	// and fails with SCAN_ACCOUNTING_NOT_IN_WORKFLOW outside workflow.
	m.Begin(ctx)
	var gid, status string
	testutil.FailErr(t, "scan_accounting", c.QueryRowContext(ctx, "SELECT group_id, status FROM scan_accounting('opengrep', 'rev-1')").Scan(&gid, &status))
	if gid != "g1" || status != "unaccounted" || acct.lastRootFilter != "/repo/a" || acct.writes != 0 || prov.AccountingWrites.Load() != 0 {
		t.Fatalf("scan_accounting mismatch: gid=%q status=%q rootFilter=%q writes=%d/%d", gid, status, acct.lastRootFilter, acct.writes, prov.AccountingWrites.Load())
	}
	m.End()

	// 5. Coded errors flow cleanly through m.Failure().
	m.Begin(ctx)
	_, err = c.QueryContext(ctx, "SELECT * FROM scan_totals_for_pass('missing-pass')")
	var coded recordrelations.CodedError
	if err == nil || !errors.As(m.Failure(), &coded) || coded.RejectCode() != scanbase.DrilldownRejectPassNotFound {
		t.Fatalf("unknown pass: err=%v failure=%v", err, m.Failure())
	}
	m.End()

	m.Begin(ctx)
	_, err = c.QueryContext(ctx, "SELECT * FROM scan_findings WHERE scan_id = 'scan-running'")
	if err == nil || !errors.As(m.Failure(), &coded) || coded.RejectCode() != scanbase.DrilldownRejectNotComplete {
		t.Fatalf("incomplete scan: err=%v failure=%v", err, m.Failure())
	}
	m.End()

	// Outside workflow -> SCAN_ACCOUNTING_NOT_IN_WORKFLOW.
	noWfReaders := &recordrelations.Readers{}
	provNoWf := &scanrecords.Provider{Coordinator: coord, Passes: passes}
	provNoWf.BindRoot(noWfReaders, scope, "")
	m2, c2 := openScanSQL(t, noWfReaders, false)
	m2.Begin(ctx)
	_, err = c2.QueryContext(ctx, "SELECT * FROM scan_accounting('opengrep', 'rev-1')")
	if err == nil || !errors.As(m2.Failure(), &coded) || coded.RejectCode() != scanrecords.ScanAccountingNotInWorkflowCode {
		t.Fatalf("outside workflow: err=%v failure=%v", err, m2.Failure())
	}
	m2.End()
}

func TestScanStatusInRecordsDBWithoutMountedRoot(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	s1 := api.CodeScan{
		ID:              "s1",
		AssessmentID:    "pass-1",
		CanonicalPath:   "/repo/a",
		Status:          api.CodeScanStatusComplete,
		CoverageStatus:  api.ScanCoverageComplete,
		FindingsByLevel: map[string]int{"critical": 1, "medium": 2},
		CreatedAt:       now,
	}
	prov := &scanrecords.Provider{
		Coordinator: &stubCoordinator{scans: map[string]api.CodeScan{"s1": s1}},
		Passes: &stubPassStore{
			passes: []scanrecords.PassRecord{
				{PassID: "pass-1", StartedAt: "2026-12-22T00:00:00Z", RequiredRoots: []scanrecords.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1"}}, State: "settled", Complete: true},
			},
		},
	}
	readers := &recordrelations.Readers{}
	prov.BindSession(readers, []scanrecords.RootScope{{RootID: "root-a", CanonicalPath: "/repo/a"}})
	m, c := openScanSQL(t, readers, true)
	ctx := t.Context()
	m.Begin(ctx)
	defer m.End()

	rows, err := c.QueryContext(ctx, "SELECT severity, open_count, current_assessment, latest_attempt FROM scan_status WHERE pass_id = 'pass-1'")
	testutil.FailErr(t, "scan_status", err)
	defer rows.Close()
	got := map[string]int64{}
	for rows.Next() {
		var sev string
		var cnt, cur, lat int64
		testutil.FailErr(t, "scan", rows.Scan(&sev, &cnt, &cur, &lat))
		if cur != 1 || lat != 1 {
			t.Fatalf("expected current=1 latest=1, got %d/%d", cur, lat)
		}
		got[sev] = cnt
	}
	if len(got) != len(scanrecords.ClosedSeverities) || got["critical"] != 1 || got["medium"] != 2 || got["high"] != 0 || got["low"] != 0 {
		t.Fatalf("scan_status counts = %v", got)
	}
}

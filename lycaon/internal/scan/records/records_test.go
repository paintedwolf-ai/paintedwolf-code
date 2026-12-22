package records_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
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

type stubGraphSource struct{}

func (stubGraphSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, nil
}

type stubBudget struct{}

func (stubBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

type stubBroker struct {
	readers     *recordrelations.Readers
	recordsOnly bool
}

func (b stubBroker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

func (b stubBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	var src relation.Source
	if !b.recordsOnly {
		src = stubGraphSource{}
	}
	return &shell.Lease{
		Acquire:       func(context.Context) (func(), error) { return func() {}, nil },
		Publish:       func(context.Context, int64, func() error) error { return nil },
		Initialized:   func(context.Context) error { return nil },
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       b.recordsOnly,
		RootID:        operand,
		Source:        src,
		RecordReaders: b.readers,
		Authorize:     func(context.Context, string) error { return nil },
		Validate:      func(context.Context) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func runSQL(ctx context.Context, readers *recordrelations.Readers, recordsOnly bool, sqlText string) (string, error) {
	var out bytes.Buffer
	operand := "root-a.db"
	if recordsOnly {
		operand = "records.db"
	}
	_, err := shell.Run(ctx, shell.Invocation{
		Args:   []string{"-readonly", operand, sqlText},
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: io.Discard,
		Broker: stubBroker{readers: readers, recordsOnly: recordsOnly},
		Budget: stubBudget{},
	})
	return strings.TrimSpace(out.String()), err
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
				Kind:     api.FindingKindSAST,
				HintCode: "SQLI",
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
	ctx := t.Context()

	// 1. scan_findings carries historical root_id, artifact_digest, scan_revision, start_column, end_column.
	out, err := runSQL(ctx, readers, false, "SELECT fingerprint, root_id, artifact_digest, scan_revision, start_column, end_column FROM scan_findings WHERE scan_id = 'scan-1'")
	testutil.FailErr(t, "scan_findings", err)
	if out != "fp-1|root-a|root-a:pkg/db.go:sha256|snap-1|7|25" {
		t.Fatalf("scan_findings mismatch: %q", out)
	}

	// 2. scan_comparison with NULL old_scan_id resolves default baseline scan-1.
	out, err = runSQL(ctx, readers, false, "SELECT change_kind, baseline_scan_id, scope_complete, withheld, is_subtotal, length(proof_digest) FROM scan_comparison('scan-2', NULL)")
	testutil.FailErr(t, "scan_comparison default baseline", err)
	if out != "new|scan-1|1|0|0|64" {
		t.Fatalf("scan_comparison mismatch: %q", out)
	}

	// 3. Pass identity: P1 complete, P2 running -> current_assessment = pass-1, latest_attempt = pass-2.
	curOut, err := runSQL(ctx, readers, false, "SELECT pass_id FROM scan_current_assessment()")
	testutil.FailErr(t, "current assessment", err)
	latOut, err := runSQL(ctx, readers, false, "SELECT pass_id FROM scan_latest_attempt()")
	testutil.FailErr(t, "latest attempt", err)
	if curOut != "pass-1" || latOut != "pass-2" {
		t.Fatalf("pass identity: current=%q latest=%q, want pass-1 / pass-2", curOut, latOut)
	}

	// 4. scan_accounting resolves root scope before computing rows, is pure read-only,
	// and fails with SCAN_ACCOUNTING_NOT_IN_WORKFLOW outside workflow.
	out, err = runSQL(ctx, readers, false, "SELECT group_id, status FROM scan_accounting('opengrep', 'rev-1')")
	testutil.FailErr(t, "scan_accounting", err)
	if out != "g1|unaccounted" || acct.lastRootFilter != "/repo/a" || acct.writes != 0 || prov.AccountingWrites.Load() != 0 {
		t.Fatalf("scan_accounting mismatch: out=%q rootFilter=%q writes=%d/%d", out, acct.lastRootFilter, acct.writes, prov.AccountingWrites.Load())
	}

	// 5. Coded errors flow cleanly through public shell.Run + shell.RecordsCodedReject.
	_, err = runSQL(ctx, readers, false, "SELECT * FROM scan_totals_for_pass('missing-pass')")
	var coded recordrelations.CodedError
	if err == nil || shell.Kind(err) != shell.RecordsCoded || !errors.As(err, &coded) || coded.RejectCode() != scanbase.DrilldownRejectPassNotFound {
		t.Fatalf("unknown pass: err=%v kind=%v", err, shell.Kind(err))
	}

	// 6. Pushdown equivalence across incomplete scans: joining scan_runs to
	//    scan_findings, scan_groups, and scan_coverage must return identical
	//    rows with and without scan_id pushdown even when an incomplete scan exists.
	for _, tc := range []struct {
		name     string
		pushed   string
		unpushed string
	}{
		{
			name:     "scan_findings",
			pushed:   "SELECT r.scan_id, f.fingerprint FROM scan_runs r JOIN scan_findings f ON f.scan_id = r.scan_id ORDER BY r.scan_id, f.fingerprint",
			unpushed: "SELECT r.scan_id, f.fingerprint FROM scan_runs r JOIN scan_findings f ON f.scan_id || '' = r.scan_id || '' ORDER BY r.scan_id, f.fingerprint",
		},
		{
			name:     "scan_groups",
			pushed:   "SELECT r.scan_id, g.group_id FROM scan_runs r JOIN scan_groups g ON g.scan_id = r.scan_id ORDER BY r.scan_id, g.group_id",
			unpushed: "SELECT r.scan_id, g.group_id FROM scan_runs r JOIN scan_groups g ON g.scan_id || '' = r.scan_id || '' ORDER BY r.scan_id, g.group_id",
		},
		{
			name:     "scan_coverage",
			pushed:   "SELECT r.scan_id, c.warning_kind FROM scan_runs r JOIN scan_coverage c ON c.scan_id = r.scan_id ORDER BY r.scan_id, c.warning_kind",
			unpushed: "SELECT r.scan_id, c.warning_kind FROM scan_runs r JOIN scan_coverage c ON c.scan_id || '' = r.scan_id || '' ORDER BY r.scan_id, c.warning_kind",
		},
		{
			name:     "incomplete_scan_findings_filter",
			pushed:   "SELECT fingerprint FROM scan_findings WHERE scan_id = 'scan-running'",
			unpushed: "SELECT fingerprint FROM scan_findings WHERE scan_id || '' = 'scan-running'",
		},
	} {
		pushedOut, pErr := runSQL(ctx, readers, false, tc.pushed)
		testutil.FailErr(t, tc.name+" pushed", pErr)
		unpushedOut, uErr := runSQL(ctx, readers, false, tc.unpushed)
		testutil.FailErr(t, tc.name+" unpushed", uErr)
		if pushedOut != unpushedOut {
			t.Fatalf("%s pushdown mismatch:\npushed:\n%s\nunpushed:\n%s", tc.name, pushedOut, unpushedOut)
		}
	}

	// Outside workflow -> SCAN_ACCOUNTING_NOT_IN_WORKFLOW.
	noWfReaders := &recordrelations.Readers{}
	provNoWf := &scanrecords.Provider{Coordinator: coord, Passes: passes}
	provNoWf.BindRoot(noWfReaders, scope, "")
	_, err = runSQL(ctx, noWfReaders, false, "SELECT * FROM scan_accounting('opengrep', 'rev-1')")
	if err == nil || shell.Kind(err) != shell.RecordsCoded || !errors.As(err, &coded) || coded.RejectCode() != scanrecords.ScanAccountingNotInWorkflowCode {
		t.Fatalf("outside workflow: err=%v kind=%v", err, shell.Kind(err))
	}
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
				{PassID: "pass-1", ProjectID: "proj-1", StartedAt: "2026-12-22T00:00:00Z", RequiredRoots: []scanrecords.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-1"}}, State: "settled", Complete: true},
				{PassID: "pass-other-project", ProjectID: "proj-2", StartedAt: "2026-12-22T01:00:00Z", RequiredRoots: []scanrecords.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-2"}}, State: "settled", Complete: true},
				{PassID: "pass-partial-access", ProjectID: "proj-1", StartedAt: "2026-12-22T02:00:00Z", RequiredRoots: []scanrecords.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-1"}, {RootID: "root-b", Incarnation: "inc-2", ProjectID: "proj-1"}}, State: "settled", Complete: true},
				{PassID: "pass-historical-unscoped", StartedAt: "2026-12-22T03:00:00Z", State: "settled", Complete: false},
			},
		},
	}
	readers := &recordrelations.Readers{}
	prov.BindSession(readers, "proj-1", []scanrecords.RootScope{{ProjectID: "proj-1", RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: "/repo/a"}})
	out, err := runSQL(t.Context(), readers, true, "SELECT pass_id, severity, open_count, current_assessment, latest_attempt FROM scan_status ORDER BY pass_id, severity")
	testutil.FailErr(t, "scan_status", err)
	want := strings.Join([]string{
		"pass-1|critical|1|1|1",
		"pass-1|high|0|1|1",
		"pass-1|info|0|1|1",
		"pass-1|low|0|1|1",
		"pass-1|medium|2|1|1",
		"pass-1|unknown|0|1|1",
	}, "\n")
	if out != want {
		t.Fatalf("scan_status mismatch:\ngot:\n%s\nwant:\n%s", out, want)
	}

	// With no accessible roots (empty, missing project, stale incarnation, or
	// withheld), scan_status must return zero rows instead of emitting false zeros.
	for _, tc := range []struct {
		name      string
		projectID string
		roots     []scanrecords.RootScope
	}{
		{name: "no_roots", projectID: "proj-1", roots: nil},
		{name: "empty_project", projectID: "", roots: []scanrecords.RootScope{{ProjectID: "proj-1", RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: "/repo/a"}}},
		{name: "stale_incarnation", projectID: "proj-1", roots: []scanrecords.RootScope{{ProjectID: "proj-1", RootID: "root-a", RootIncarnation: "inc-stale", CanonicalPath: "/repo/a"}}},
		{name: "withheld_root", projectID: "proj-1", roots: []scanrecords.RootScope{{ProjectID: "proj-1", RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: "/repo/a", Withheld: true}}},
	} {
		emptyReaders := &recordrelations.Readers{}
		prov.BindSession(emptyReaders, tc.projectID, tc.roots)
		emptyOut, err := runSQL(t.Context(), emptyReaders, true, "SELECT pass_id, severity, open_count FROM scan_status")
		testutil.FailErr(t, "scan_status "+tc.name, err)
		if emptyOut != "" {
			t.Fatalf("scan_status %s emitted false rows:\n%s", tc.name, emptyOut)
		}
	}
}

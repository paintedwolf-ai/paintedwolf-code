package records_test

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubCoordinator struct {
	scanbase.ScanCoordinator
	scans       map[string]api.CodeScan
	compareResp map[string]*scanbase.Comparison
	compareErr  map[string]error
	prevByID    map[string]*api.CodeScan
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

func (s *stubCoordinator) PreviousComplete(ctx context.Context, scan api.CodeScan, visible scanbase.ScanVisible) (*api.CodeScan, error) {
	prev := s.prevByID[scan.ID]
	if prev != nil && visible != nil {
		ok, err := visible(ctx, *prev)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
	}
	return prev, nil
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
	passes    []scanbase.PassRecord
	fullPass  map[string]*scanbase.FullPass
	rootScope map[string][]scanbase.PassRecord
	passScans map[string][]api.CodeScan
}

func (s *stubPassStore) ListPassesWithScansForProject(_ context.Context, projectID string, _ scanbase.PassStatusOptions) ([]scanbase.PassWithScans, error) {
	var out []scanbase.PassWithScans
	for _, p := range s.passes {
		if p.ProjectID != projectID {
			continue
		}
		out = append(out, scanbase.PassWithScans{
			Pass:             p,
			Scans:            append([]api.CodeScan(nil), s.passScans[p.PassID]...),
			FindingsHydrated: true,
		})
	}
	return out, nil
}

func (s *stubPassStore) PassGaps(context.Context, string, string, string, string) ([]scanbase.PassGap, error) {
	return nil, nil
}

func (s *stubPassStore) scopedPasses(projectID, rootID, incarnation string) []scanbase.PassRecord {
	source := s.passes
	if s.rootScope != nil {
		source = s.rootScope[rootID]
	}
	var out []scanbase.PassRecord
	for _, p := range source {
		if p.ProjectID != projectID {
			continue
		}
		for _, rr := range p.RequiredRoots {
			if rr.RootID == rootID && (incarnation == "" || rr.Incarnation == incarnation) {
				out = append(out, p)
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b scanbase.PassRecord) int {
		if c := cmp.Compare(b.StartedAt, a.StartedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.StartOrder, a.StartOrder); c != 0 {
			return c
		}
		return cmp.Compare(b.PassID, a.PassID)
	})
	return out
}

func (s *stubPassStore) OpenReadSession(context.Context) (scanrecords.PassReadSession, error) {
	return &stubPassReadSession{store: s}, nil
}

type stubPassReadSession struct {
	store *stubPassStore
}

func (r *stubPassReadSession) Close() {}

func (r *stubPassReadSession) passWithScans(p scanbase.PassRecord) scanbase.PassWithScans {
	var phases map[scanbase.FullPassTarget]api.FullPassMemberPhase
	if fp := r.store.fullPass[p.PassID]; fp != nil {
		phases = make(map[scanbase.FullPassTarget]api.FullPassMemberPhase, len(fp.Members))
		for _, m := range fp.Members {
			path := m.CanonicalPath
			if path == "" {
				path = fp.CanonicalPath
			}
			phases[scanbase.FullPassTarget{CanonicalPath: path, ScannerID: m.ScannerID}] = m.Phase
		}
	}
	return scanbase.PassWithScans{
		Pass:             p,
		Scans:            append([]api.CodeScan(nil), r.store.passScans[p.PassID]...),
		MemberPhases:     phases,
		FindingsHydrated: true,
	}
}

func (r *stubPassReadSession) PassesForScope(_ context.Context, projectID, rootID, incarnation, _ string) ([]scanbase.PassWithScans, error) {
	passes := r.store.scopedPasses(projectID, rootID, incarnation)
	out := make([]scanbase.PassWithScans, 0, len(passes))
	for _, p := range passes {
		out = append(out, r.passWithScans(p))
	}
	return out, nil
}

func (r *stubPassReadSession) PassDetail(_ context.Context, passID, _ string, _ bool) (*scanbase.PassWithScans, error) {
	for _, p := range r.store.passes {
		if p.PassID == passID {
			item := r.passWithScans(p)
			return &item, nil
		}
	}
	for _, list := range r.store.rootScope {
		for _, p := range list {
			if p.PassID == passID {
				item := r.passWithScans(p)
				return &item, nil
			}
		}
	}
	return nil, nil
}

func (r *stubPassReadSession) PassesForProject(ctx context.Context, projectID string, opts scanbase.PassStatusOptions) ([]scanbase.PassWithScans, error) {
	return r.store.ListPassesWithScansForProject(ctx, projectID, opts)
}

func (r *stubPassReadSession) ScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error) {
	return r.store.ListScopedScans(ctx, projectID, rootID, incarnation, canonicalPath, limit, hydrateFindings)
}

func (r *stubPassReadSession) ScanByID(_ context.Context, scanID string) (*api.CodeScan, error) {
	for _, scans := range r.store.passScans {
		for _, sc := range scans {
			if sc.ID == scanID {
				cp := sc
				return &cp, nil
			}
		}
	}
	return nil, nil
}

func (r *stubPassReadSession) SessionScans(_ context.Context, _, scanID string, _ func(string) bool) ([]api.CodeScan, error) {
	var out []api.CodeScan
	for _, pass := range r.store.passes {
		for _, sc := range r.store.passScans[pass.PassID] {
			if scanID == "" || sc.ID == scanID {
				out = append(out, sc)
			}
		}
	}
	return out, nil
}

func (r *stubPassReadSession) ResolveScanPass(ctx context.Context, projectID, rootID, incarnation, canonicalPath, scanID string) (string, bool, error) {
	return r.store.ResolveScanPassForScope(ctx, projectID, rootID, incarnation, canonicalPath, scanID)
}

func (r *stubPassReadSession) PassGaps(ctx context.Context, projectID, rootID, incarnation, canonicalPath string) ([]scanbase.PassGap, error) {
	return r.store.PassGaps(ctx, projectID, rootID, incarnation, canonicalPath)
}

func (s *stubPassStore) ResolveScanPassForScope(_ context.Context, projectID, rootID, incarnation, _, scanID string) (string, bool, error) {
	for _, p := range s.scopedPasses(projectID, rootID, incarnation) {
		for _, sc := range s.passScans[p.PassID] {
			if sc.ID == scanID {
				return p.PassID, true, nil
			}
		}
	}
	return "", false, nil
}

func (s *stubPassStore) ListScopedScans(_ context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, _ bool) ([]api.CodeScan, bool, error) {
	passes := s.scopedPasses(projectID, rootID, incarnation)
	if limit <= 0 {
		limit = 500
	}
	seen := make(map[string]bool)
	var out []api.CodeScan
	for _, p := range passes {
		for _, sc := range s.passScans[p.PassID] {
			if sc.CanonicalPath != canonicalPath || seen[sc.ID] {
				continue
			}
			seen[sc.ID] = true
			sc.AssessmentID = p.PassID
			out = append(out, sc)
		}
	}
	truncated := len(out) > limit
	if truncated {
		out = out[:limit]
	}
	return out, truncated, nil
}

func (s *stubPassStore) FullPass(_ context.Context, passID string) (*scanbase.FullPass, error) {
	return s.fullPass[passID], nil
}

type stubAccounting struct {
	preview        scanrecords.AccountingPreview
	err            error
	run            scanrecords.RunInventory
	reads          int
	lastRootFilter string
}

func (s *stubAccounting) RunInventory(context.Context, string, scanfindings.InventoryScope) (scanrecords.RunInventory, error) {
	return s.run, s.err
}

func (s *stubAccounting) PreviewAccounting(_ context.Context, _ string, scope scanfindings.InventoryScope, _ scanfindings.SetAside, _ string) (scanrecords.AccountingPreview, error) {
	s.reads++
	s.lastRootFilter = scope.RootPath
	return s.preview, s.err
}

func allPaths(context.Context) (scanfindings.PathScope, error) {
	return scanfindings.PathScope{}, nil
}

func sessionScope(scope scanrecords.SessionSummaryScope) func(context.Context) (scanrecords.SessionSummaryScope, error) {
	return func(context.Context) (scanrecords.SessionSummaryScope, error) { return scope, nil }
}

func runSQL(ctx context.Context, readers *recordrelations.Readers, recordsOnly bool, sqlText string) (string, error) {
	out, _, err := recordtest.Query(ctx, readers, recordsOnly, sqlText)
	return out, err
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
		FindingSetID:      "set-1",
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
			"scan-1->scan-running": &scanbase.CompareReject{Code: policycode.ScanCompareNotComplete},
		},
	}
	passes := &stubPassStore{
		passes: []scanbase.PassRecord{
			{PassID: "pass-2", ProjectID: "proj-a", StartedAt: "2026-12-22T00:05:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-a"}}, State: "running", Complete: false},
			{PassID: "pass-1", ProjectID: "proj-a", StartedAt: "2026-12-22T00:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-a"}}, State: "settled", Complete: true},
		},
		passScans: map[string][]api.CodeScan{
			"pass-1": {s1, sRunning},
			"pass-2": {s2},
		},
	}
	acct := &stubAccounting{
		preview: scanrecords.AccountingPreview{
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
		ScannedDigest: func(_ context.Context, revision, rootPath, path string) (string, error) {
			return revision + ":" + rootPath + "/" + path, nil
		},
	}
	scope := scanrecords.RootScope{Readable: allPaths, ProjectID: "proj-a", RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: "/repo/a", Audience: "coord"}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scope, "sess-1")
	ctx := t.Context()

	// 1. scan_findings carries historical root_id, artifact_digest, scan_revision, start_column, end_column.
	out, err := runSQL(ctx, readers, false, "SELECT fingerprint, root_id, artifact_digest, scan_revision, start_column, end_column FROM scan_findings WHERE scan_id = 'scan-1'")
	testutil.FailErr(t, "scan_findings", err)
	if out != "fp-1|root-a|snap-1:/repo/a/pkg/db.go|snap-1|7|25" {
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

	// 4. scan_accounting resolves root scope before computing rows
	// and fails with SCAN_ACCOUNTING_NOT_IN_WORKFLOW outside workflow.
	out, err = runSQL(ctx, readers, false, "SELECT group_id, status FROM scan_accounting('opengrep', 'rev-1')")
	testutil.FailErr(t, "scan_accounting", err)
	if out != "g1|unaccounted" || acct.lastRootFilter != "/repo/a" {
		t.Fatalf("scan_accounting mismatch: out=%q rootFilter=%q", out, acct.lastRootFilter)
	}

	// 5. Coded errors flow cleanly through public shell.Run + shell.RecordsCodedReject.
	_, err = runSQL(ctx, readers, false, "SELECT * FROM scan_totals_for_pass('missing-pass')")
	var coded recordrelations.CodedError
	if err == nil || shell.Kind(err) != shell.RecordsCoded || !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanPassNotFound {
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
	} {
		pushedOut, pErr := runSQL(ctx, readers, false, tc.pushed)
		testutil.FailErr(t, tc.name+" pushed", pErr)
		unpushedOut, uErr := runSQL(ctx, readers, false, tc.unpushed)
		testutil.FailErr(t, tc.name+" unpushed", uErr)
		if pushedOut == "" || pushedOut != unpushedOut {
			t.Fatalf("%s pushdown mismatch:\npushed:\n%s\nunpushed:\n%s", tc.name, pushedOut, unpushedOut)
		}
	}

	// Outside workflow -> SCAN_ACCOUNTING_NOT_IN_WORKFLOW.
	noWfReaders := &recordrelations.Readers{}
	provNoWf := &scanrecords.Provider{Coordinator: coord, Passes: passes}
	provNoWf.BindRoot(noWfReaders, scope, "")
	_, err = runSQL(ctx, noWfReaders, false, "SELECT * FROM scan_accounting('opengrep', 'rev-1')")
	if err == nil || shell.Kind(err) != shell.RecordsCoded || !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanAccountingNotInWorkflow {
		t.Fatalf("outside workflow: err=%v kind=%v", err, shell.Kind(err))
	}
}

func TestScanStatusInRecordsDBWithoutMountedRoot(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	mkFinding := func(fp string, lvl api.FindingLevel, disp api.FindingDisposition) api.SecurityFinding {
		f := api.SecurityFinding{
			RuleID:       "r1",
			Level:        lvl,
			Message:      "msg",
			Fingerprints: api.SecurityFindingFingerprints{Primary: fp},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		}
		if disp != "" {
			f.Properties = &api.SecurityFindingProperties{
				Lycaon: &api.SecurityFindingLycaonProperties{Disposition: disp},
			}
		}
		return f
	}
	// pass-1 has 1 open critical, 1 reopened medium, 1 open medium, and 1 false_positive high (excluded).
	sCurrent := api.CodeScan{
		ID:             "s-current",
		AssessmentID:   "pass-1",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		Findings: []api.SecurityFinding{
			mkFinding("fp-crit", api.FindingLevelCritical, ""),
			mkFinding("fp-med-open", api.FindingLevelMedium, ""),
			mkFinding("fp-med-reopened", api.FindingLevelMedium, api.FindingDisposition("reopened")),
			mkFinding("fp-high-fp", api.FindingLevelHigh, api.FindingDispositionFP),
		},
		CreatedAt: now,
	}
	// pass-zero has a complete scan with genuinely zero findings.
	sZero := api.CodeScan{
		ID:             "s-zero",
		AssessmentID:   "pass-zero",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		FindingsStored: new(0),
		CreatedAt:      now.Add(-time.Minute),
	}
	// pass-old is an older pass with a nonzero finding whose scan is pushed
	// beyond a 500-row Coordinator.List page by 505 newer unrelated scans.
	sOld := api.CodeScan{
		ID:             "s-old",
		AssessmentID:   "pass-old",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		Findings: []api.SecurityFinding{
			mkFinding("fp-old-high", api.FindingLevelHigh, ""),
		},
		CreatedAt: now.Add(-24 * time.Hour),
	}
	allScans := map[string]api.CodeScan{
		"s-current": sCurrent,
		"s-zero":    sZero,
		"s-old":     sOld,
	}
	for i := 0; i < 505; i++ {
		id := "s-filler-" + strings.Repeat("x", 0) + time.Duration(i).String()
		allScans[id] = api.CodeScan{
			ID:             id,
			AssessmentID:   "pass-filler",
			CanonicalPath:  "/repo/a",
			Status:         api.CodeScanStatusComplete,
			CoverageStatus: api.ScanCoverageComplete,
			CreatedAt:      now.Add(-time.Duration(i) * time.Second),
		}
	}
	prov := &scanrecords.Provider{
		Coordinator: &stubCoordinator{scans: allScans},
		Passes: &stubPassStore{
			passes: []scanbase.PassRecord{
				{PassID: "pass-1", ProjectID: "proj-1", StartedAt: "2026-12-22T02:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-1"}}, State: "settled", Complete: true},
				{PassID: "pass-zero", ProjectID: "proj-1", StartedAt: "2026-12-22T01:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-1"}}, State: "settled", Complete: true},
				{PassID: "pass-old", ProjectID: "proj-1", StartedAt: "2026-12-21T00:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-1"}}, State: "settled", Complete: true},
				{PassID: "pass-other-project", ProjectID: "proj-2", StartedAt: "2026-12-22T03:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-2"}}, State: "settled", Complete: true},
			},
			passScans: map[string][]api.CodeScan{
				"pass-1":    {sCurrent},
				"pass-zero": {sZero},
				"pass-old":  {sOld},
			},
		},
	}

	// (a) Unmounted authorized session (zero mounted roots) reads proj-1's
	//     current, genuine-zero, and beyond-500-page older passes accurately.
	readers := &recordrelations.Readers{}
	prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{
		ProjectID:  "proj-1",
		SessionID:  "sess-unmounted",
		Authorized: true,
		Folders:    []scanfindings.InventoryScope{{RootPath: "/repo/a"}},
	}))
	out, err := runSQL(t.Context(), readers, true, "SELECT pass_id, severity, open_count, current_assessment, latest_attempt FROM scan_status WHERE pass_id = 'pass-1' ORDER BY severity")
	testutil.FailErr(t, "scan_status pass-1", err)
	want := strings.Join([]string{
		"pass-1|critical|1|1|1",
		"pass-1|high|0|1|1",
		"pass-1|info|0|1|1",
		"pass-1|low|0|1|1",
		"pass-1|medium|2|1|1",
		"pass-1|unknown|0|1|1",
	}, "\n")
	if out != want {
		t.Fatalf("scan_status pass-1 mismatch:\ngot:\n%s\nwant:\n%s", out, want)
	}
	zeroOut, err := runSQL(t.Context(), readers, true, "SELECT SUM(open_count), COUNT(*) FROM scan_status WHERE pass_id = 'pass-zero'")
	testutil.FailErr(t, "scan_status pass-zero", err)
	if zeroOut != "0|6" {
		t.Fatalf("genuine zero pass = %q, want 0|6", zeroOut)
	}
	oldOut, err := runSQL(t.Context(), readers, true, "SELECT severity, open_count FROM scan_status WHERE pass_id = 'pass-old' AND open_count > 0")
	testutil.FailErr(t, "scan_status pass-old", err)
	if oldOut != "high|1" {
		t.Fatalf("older pass beyond 500-row page = %q, want high|1", oldOut)
	}
	foreignOut, err := runSQL(t.Context(), readers, true, "SELECT COUNT(*) FROM scan_status WHERE pass_id = 'pass-other-project'")
	testutil.FailErr(t, "scan_status foreign", err)
	if foreignOut != "0" {
		t.Fatalf("foreign project pass leaked into scan_status: %q", foreignOut)
	}

	// A session that cannot be read fails the query; no rows would mean no passes.
	unread := &recordrelations.Readers{}
	prov.BindSession(unread, func(context.Context) (scanrecords.SessionSummaryScope, error) {
		return scanrecords.SessionSummaryScope{}, errors.New("session unread")
	})
	if out, err := runSQL(t.Context(), unread, true, "SELECT pass_id FROM scan_status"); err == nil {
		t.Errorf("scan_status of an unread session = %q, want an error", out)
	}

	// (b) A reader who is not admitted gets no rows, and hears that they are withheld.
	for _, tc := range []struct {
		name  string
		scope scanrecords.SessionSummaryScope
	}{
		{name: "denied", scope: scanrecords.SessionSummaryScope{ProjectID: "proj-1", SessionID: "sess-denied", Authorized: false}},
		{name: "empty_project", scope: scanrecords.SessionSummaryScope{ProjectID: "", SessionID: "sess-1", Authorized: true}},
	} {
		deniedReaders := &recordrelations.Readers{}
		prov.BindSession(deniedReaders, sessionScope(tc.scope))
		status, statusGaps, err := deniedReaders.ScanStatus(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "scan_status "+tc.name, err)
		details, detailGaps, err := deniedReaders.ScanDetails(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "scan_details "+tc.name, err)
		if len(status) != 0 || len(details) != 0 {
			t.Fatalf("%s leaked rows: status %+v, details %+v", tc.name, status, details)
		}
		withheld := func(rel recordrelations.Name) []recordrelations.Incomplete {
			return []recordrelations.Incomplete{{Reason: recordrelations.ReasonWithheld, Subject: string(rel), Count: 1}}
		}
		if !slices.Equal(statusGaps, withheld(recordrelations.ScanStatus)) || !slices.Equal(detailGaps, withheld(recordrelations.ScanDetails)) {
			t.Errorf("%s: status gaps %+v, detail gaps %+v, want one withheld gap each", tc.name, statusGaps, detailGaps)
		}
	}
}

func TestRootScanReadersIsolateOverlappingProjectsAndIncarnation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	mkScan := func(id, passID, sessID, wfID, fp string) api.CodeScan {
		return api.CodeScan{
			ID:               id,
			AssessmentID:     passID,
			CanonicalPath:    "/repo/shared",
			ScannerID:        "opengrep",
			Status:           api.CodeScanStatusComplete,
			CoverageStatus:   api.ScanCoverageComplete,
			SourceSnapshotID: "snap-" + id,
			SessionID:        sessID,
			WorkflowRunID:    wfID,
			FindingsCount:    1,
			FindingsByLevel:  map[string]int{"high": 1},
			Findings: []api.SecurityFinding{{
				RuleID:       "rule." + id,
				Level:        api.FindingLevelHigh,
				Message:      "finding " + fp,
				Fingerprints: api.SecurityFindingFingerprints{Primary: fp},
				Tool:         api.ToolDescriptor{DriverID: "opengrep"},
				Locations:    []api.SecurityFindingLocation{{URI: "shared.go", StartLine: 1}},
			}},
			CreatedAt: now,
		}
	}
	sP1 := mkScan("scan-p1", "pass-p1", "sess-p1", "wf-p1", "fp-p1-only")
	sP2 := mkScan("scan-p2", "pass-p2", "sess-p2", "wf-p2", "fp-p2-only")

	prov := &scanrecords.Provider{
		Coordinator: &stubCoordinator{scans: map[string]api.CodeScan{sP1.ID: sP1, sP2.ID: sP2}},
		Passes: &stubPassStore{
			passes: []scanbase.PassRecord{
				{PassID: "pass-p1", ProjectID: "proj-1", StartedAt: "2026-12-22T01:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-p1", Incarnation: "inc-1", ProjectID: "proj-1", CanonicalPath: "/repo/shared"}}, State: "settled", Complete: true},
				{PassID: "pass-p2", ProjectID: "proj-2", StartedAt: "2026-12-22T02:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-p2", Incarnation: "inc-1", ProjectID: "proj-2", CanonicalPath: "/repo/shared"}}, State: "settled", Complete: true},
			},
			passScans: map[string][]api.CodeScan{
				"pass-p1": {sP1},
				"pass-p2": {sP2},
			},
		},
	}

	p1Readers := &recordrelations.Readers{}
	prov.BindRoot(p1Readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-1",
		RootID:          "root-p1",
		RootIncarnation: "inc-1",
		CanonicalPath:   "/repo/shared",
		Audience:        "sess-p1:workflow",
	}, "sess-p1")
	p2Readers := &recordrelations.Readers{}
	prov.BindRoot(p2Readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-2",
		RootID:          "root-p2",
		RootIncarnation: "inc-1",
		CanonicalPath:   "/repo/shared",
		Audience:        "sess-p2:workflow",
	}, "sess-p2")

	// proj-1 sees ONLY scan-p1 / fp-p1-only across scan_runs, scan_findings, and joins.
	gotP1Runs, err := runSQL(ctx, p1Readers, false, "SELECT scan_id, session_id, workflow_run_id FROM scan_runs")
	testutil.FailErr(t, "p1 scan_runs", err)
	if gotP1Runs != "scan-p1|sess-p1|wf-p1" {
		t.Fatalf("p1 scan_runs = %q, want scan-p1|sess-p1|wf-p1", gotP1Runs)
	}
	gotP1Findings, err := runSQL(ctx, p1Readers, false, "SELECT r.scan_id, f.fingerprint FROM scan_runs r JOIN scan_findings f ON f.scan_id = r.scan_id")
	testutil.FailErr(t, "p1 join", err)
	if gotP1Findings != "scan-p1|fp-p1-only" {
		t.Fatalf("p1 findings = %q, want scan-p1|fp-p1-only", gotP1Findings)
	}
	// Direct foreign scan_id lookup on proj-1 is refused with
	// SCAN_NOT_FOUND / SCAN_PASS_NOT_FOUND / SCAN_COMPARE_PROJECT_MISMATCH.
	var coded recordrelations.CodedError
	if out, err := runSQL(ctx, p1Readers, false, "SELECT fingerprint FROM scan_findings WHERE scan_id = 'scan-p2'"); out != "" || !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanNotFound {
		t.Fatalf("p1 foreign scan_findings = %q, err = %v, want SCAN_NOT_FOUND", out, err)
	}
	if _, err := runSQL(ctx, p1Readers, false, "SELECT * FROM scan_totals('scan-p2')"); !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanNotFound {
		t.Fatalf("p1 scan_totals(foreign) err = %v, want SCAN_NOT_FOUND", err)
	}
	if _, err := runSQL(ctx, p1Readers, false, "SELECT * FROM scan_totals_for_pass('pass-p2')"); !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanPassNotFound {
		t.Fatalf("p1 scan_totals_for_pass(foreign) err = %v, want SCAN_PASS_NOT_FOUND", err)
	}
	if _, err := runSQL(ctx, p1Readers, false, "SELECT * FROM scan_comparison('scan-p2', 'scan-p1')"); !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanCompareProjectMismatch {
		t.Fatalf("p1 scan_comparison(foreign) err = %v, want SCAN_COMPARE_PROJECT_MISMATCH", err)
	}

	// proj-2 sees ONLY scan-p2 / fp-p2-only.
	gotP2Findings, err := runSQL(ctx, p2Readers, false, "SELECT scan_id, fingerprint FROM scan_findings")
	testutil.FailErr(t, "p2 scan_findings", err)
	if gotP2Findings != "scan-p2|fp-p2-only" {
		t.Fatalf("p2 findings = %q, want scan-p2|fp-p2-only", gotP2Findings)
	}

	// Changed incarnation on proj-1 (inc-2 vs frozen inc-1): all root/scan readers exclude stale pass-p1/scan-p1.
	staleReaders := &recordrelations.Readers{}
	prov.BindRoot(staleReaders, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-1",
		RootID:          "root-p1",
		RootIncarnation: "inc-2",
		CanonicalPath:   "/repo/shared",
		Audience:        "sess-p1:workflow",
	}, "sess-p1")
	staleRuns, err := runSQL(ctx, staleReaders, false, "SELECT scan_id FROM scan_runs")
	testutil.FailErr(t, "stale incarnation scan_runs", err)
	if staleRuns != "" {
		t.Fatalf("stale incarnation leaked scan_runs: %q", staleRuns)
	}
	if out, err := runSQL(ctx, staleReaders, false, "SELECT fingerprint FROM scan_findings WHERE scan_id = 'scan-p1'"); out != "" || !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanNotFound {
		t.Fatalf("stale incarnation scan_findings = %q, err = %v, want SCAN_NOT_FOUND", out, err)
	}
	if _, err := runSQL(ctx, staleReaders, false, "SELECT * FROM scan_totals('scan-p1')"); !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanNotFound {
		t.Fatalf("stale incarnation scan_totals err = %v, want SCAN_NOT_FOUND", err)
	}

	// Missing ProjectID fails closed (never falls back to physical path equality).
	unscopedReaders := &recordrelations.Readers{}
	prov.BindRoot(unscopedReaders, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "",
		RootID:          "root-p1",
		RootIncarnation: "inc-1",
		CanonicalPath:   "/repo/shared",
	}, "sess-p1")
	unscopedRuns, err := runSQL(ctx, unscopedReaders, false, "SELECT scan_id FROM scan_runs")
	testutil.FailErr(t, "unscoped scan_runs", err)
	if unscopedRuns != "" {
		t.Fatalf("missing ProjectID leaked scan_runs via path equality: %q", unscopedRuns)
	}
	if out, err := runSQL(ctx, unscopedReaders, false, "SELECT fingerprint FROM scan_findings WHERE scan_id = 'scan-p1'"); out != "" || !errors.As(err, &coded) || coded.RejectCode() != policycode.ScanNotFound {
		t.Fatalf("unscoped scan_findings = %q, err = %v, want SCAN_NOT_FOUND", out, err)
	}
}

// TestRootScanReadersParityAcrossForeignPageBoundary proves that newer foreign
// scans sharing a canonical path (>500 rows) cannot displace an older authorized
// scan: direct lookup, unfiltered reader, and join all return the exact same row.
func TestRootScanReadersParityAcrossForeignPageBoundary(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	authScan := api.CodeScan{
		ID:               "scan-auth-old",
		AssessmentID:     "pass-auth-old",
		CanonicalPath:    "/repo/shared",
		ScannerID:        "opengrep",
		Status:           api.CodeScanStatusComplete,
		CoverageStatus:   api.ScanCoverageComplete,
		SourceSnapshotID: "snap-auth-old",
		SessionID:        "sess-auth",
		FindingsCount:    1,
		FindingsByLevel:  map[string]int{"high": 1},
		Findings: []api.SecurityFinding{{
			RuleID:       "rule.auth.old",
			Level:        api.FindingLevelHigh,
			Message:      "authorized older finding",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-auth-old"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "shared.go", StartLine: 10}},
		}},
		CreatedAt: now.Add(-48 * time.Hour),
	}
	allScans := map[string]api.CodeScan{authScan.ID: authScan}
	foreignScans := make([]api.CodeScan, 0, 550)
	for i := 0; i < 550; i++ {
		id := "scan-foreign-" + time.Duration(i).String()
		sc := api.CodeScan{
			ID:               id,
			AssessmentID:     "pass-foreign-new",
			CanonicalPath:    "/repo/shared",
			ScannerID:        "opengrep",
			Status:           api.CodeScanStatusComplete,
			CoverageStatus:   api.ScanCoverageComplete,
			SourceSnapshotID: "snap-foreign",
			SessionID:        "sess-foreign",
			CreatedAt:        now.Add(-time.Duration(i) * time.Second),
		}
		allScans[id] = sc
		foreignScans = append(foreignScans, sc)
	}
	prov := &scanrecords.Provider{
		Coordinator: &stubCoordinator{scans: allScans},
		Passes: &stubPassStore{
			passes: []scanbase.PassRecord{
				{PassID: "pass-auth-old", ProjectID: "proj-auth", StartedAt: "2026-12-20T00:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-auth", Incarnation: "inc-1", ProjectID: "proj-auth", CanonicalPath: "/repo/shared"}}, State: "settled", Complete: true},
				{PassID: "pass-foreign-new", ProjectID: "proj-foreign", StartedAt: "2026-12-22T00:00:00Z", RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-foreign", Incarnation: "inc-1", ProjectID: "proj-foreign", CanonicalPath: "/repo/shared"}}, State: "settled", Complete: true},
			},
			passScans: map[string][]api.CodeScan{
				"pass-auth-old":    {authScan},
				"pass-foreign-new": foreignScans,
			},
		},
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable:        allPaths,
		ProjectID:       "proj-auth",
		RootID:          "root-auth",
		RootIncarnation: "inc-1",
		CanonicalPath:   "/repo/shared",
		Audience:        "sess-auth:workflow",
	}, "sess-auth")

	direct, err := runSQL(ctx, readers, false, "SELECT scan_id, fingerprint FROM scan_findings WHERE scan_id = 'scan-auth-old'")
	testutil.FailErr(t, "direct lookup", err)
	unfiltered, err := runSQL(ctx, readers, false, "SELECT scan_id, fingerprint FROM scan_findings")
	testutil.FailErr(t, "unfiltered reader", err)
	joined, err := runSQL(ctx, readers, false, "SELECT r.scan_id, f.fingerprint FROM scan_runs r JOIN scan_findings f ON f.scan_id = r.scan_id")
	testutil.FailErr(t, "joined reader", err)
	const want = "scan-auth-old|fp-auth-old"
	if direct != want || unfiltered != want || joined != want {
		t.Fatalf("page-boundary parity mismatch: direct=%q unfiltered=%q joined=%q, want %q", direct, unfiltered, joined, want)
	}
}

func TestScanFindingsSeverityNormalizationAndDigestErrorPropagation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	s1 := api.CodeScan{
		ID: "scan-1", AssessmentID: "pass-1", CanonicalPath: "/repo/a", ScannerID: "opengrep",
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete,
		SourceSnapshotID: "snap-1", SessionID: "sess-1", CreatedAt: now,
		Findings: []api.SecurityFinding{
			{Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-err"}, Level: api.FindingLevel("error"), Locations: []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}}},
			{Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-crit"}, Level: api.FindingLevel("CRITICAL"), Locations: []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}}},
		},
	}
	coord := &stubCoordinator{
		scans: map[string]api.CodeScan{"scan-1": s1},
	}
	passes := &stubPassStore{
		passes: []scanbase.PassRecord{{
			PassID: "pass-1", ProjectID: "proj-a", StartedAt: "2026-12-22T00:00:00Z",
			RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-a", CanonicalPath: "/repo/a"}},
			State:         "settled", Complete: true,
		}},
		passScans: map[string][]api.CodeScan{"pass-1": {s1}},
	}
	scope := scanrecords.RootScope{
		Readable: allPaths, ProjectID: "proj-a", RootID: "root-a", RootIncarnation: "inc-1",
		CanonicalPath: "/repo/a", Audience: "coord",
	}

	t.Run("normalizes vendor severities via shared rules", func(t *testing.T) {
		prov := &scanrecords.Provider{Coordinator: coord, Passes: passes}
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scope, "sess-1")
		out, err := runSQL(ctx, readers, false, "SELECT fingerprint, severity, severity_rank FROM scan_findings ORDER BY severity_rank ASC, fingerprint")
		testutil.FailErr(t, "scan_findings vendor severity", err)
		want := "fp-crit|critical|0\nfp-err|high|1"
		if out != want {
			t.Fatalf("got %q, want %q", out, want)
		}
	})

	t.Run("propagates ScannedDigest errors instead of emitting empty digest", func(t *testing.T) {
		prov := &scanrecords.Provider{
			Coordinator: coord,
			Passes:      passes,
			ScannedDigest: func(_ context.Context, _, _, _ string) (string, error) {
				return "", errors.New("snapshot store unavailable")
			},
		}
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scope, "sess-1")
		_, err := runSQL(ctx, readers, false, "SELECT fingerprint, artifact_digest FROM scan_findings")
		if err == nil {
			t.Fatal("expected ScannedDigest error propagation, got nil")
		}
	})
}

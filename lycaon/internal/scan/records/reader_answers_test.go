package records_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

const answerRoot = "/repo/a"

func answerScan(id, passID, scanner string, findings ...api.SecurityFinding) api.CodeScan {
	return api.CodeScan{
		ID: id, AssessmentID: passID, CanonicalPath: answerRoot, ScannerID: scanner,
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, SourceSnapshotID: "snap",
		FindingsCount: len(findings), FindingsByLevel: scanfindings.CountFindingsByLevel(findings), Findings: findings,
		CreatedAt: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
	}
}

func disposed(f api.SecurityFinding, disposition api.FindingDisposition) api.SecurityFinding {
	f.Properties.Lycaon.Disposition = disposition
	return f
}

// runAccounting accounts for the scans of one settled workflow run.
type runAccounting struct{ scans []api.CodeScan }

func (r runAccounting) RunInventory(_ context.Context, _ string, scope scanfindings.InventoryScope) (scanrecords.RunInventory, error) {
	kept, _ := scope.Scans(r.scans)
	revision, err := scanfindings.InventoryRevision(kept)
	out := scanrecords.RunInventory{Revision: revision}
	for _, s := range kept {
		out.ScanIDs = append(out.ScanIDs, s.ID)
	}
	return out, err
}

func (r runAccounting) PreviewAccounting(ctx context.Context, sessionID string, scope scanfindings.InventoryScope, selector scanfindings.SetAside, expected string) (scanrecords.AccountingPreview, error) {
	run, err := r.RunInventory(ctx, sessionID, scope)
	if err != nil {
		return scanrecords.AccountingPreview{}, err
	}
	kept, withheld := scope.Scans(r.scans)
	out := scanrecords.AccountingPreview{InventoryRevision: run.Revision, RevisionMoved: expected != run.Revision, Withheld: withheld, ScopeComplete: !withheld, IsSubtotal: withheld, Scans: kept}
	for _, g := range scanfindings.InventoryGroups(scanfindings.InventoryFindings(kept)) {
		out.Rows = append(out.Rows, scanrecords.AccountingRow{GroupID: g.ID, Status: "unaccounted", Selected: selector.Covers(g)})
	}
	return out, nil
}

type answerPass struct {
	id, state string
	wanted    []string
	scans     []api.CodeScan
}

func answerProvider(run []api.CodeScan, passes ...answerPass) *scanrecords.Provider {
	coord := &stubCoordinator{scans: map[string]api.CodeScan{}, compareResp: map[string]*scanbase.Comparison{}}
	store := &stubPassStore{passScans: map[string][]api.CodeScan{}}
	for i, p := range passes {
		store.passes = append(store.passes, scanbase.PassRecord{
			PassID: p.id, ProjectID: "proj-a", StartedAt: "2026-12-22T00:00:00Z", StartOrder: int64(len(passes) - i),
			Scanners: p.wanted, HasFrozenRoots: true, State: p.state,
			RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-a", CanonicalPath: answerRoot, Scanners: p.wanted}},
		})
		store.passScans[p.id] = p.scans
		for _, s := range p.scans {
			coord.scans[s.ID] = s
		}
	}
	return &scanrecords.Provider{Coordinator: coord, Passes: store, Accounting: runAccounting{scans: run}}
}

func answerReaders(prov *scanrecords.Provider, readable scanrecords.Readable) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable: readable, ProjectID: "proj-a", RootID: "root-a", RootIncarnation: "inc-1", CanonicalPath: answerRoot, Audience: "coord",
	}, "sess-1")
	prov.BindSession(readers, func(ctx context.Context) (scanrecords.SessionSummaryScope, error) {
		visible, err := readable(ctx)
		return scanrecords.SessionSummaryScope{
			ProjectID: "proj-a", SessionID: "sess-1", Authorized: true,
			Folders: []scanfindings.InventoryScope{{RootPath: answerRoot, Readable: visible.Readable, Restricted: visible.Restricted}},
		}, err
	})
	return readers
}

// Every scan relation drops what the reader may not see before it counts, says
// that it did, and answers nothing when the reader's filter cannot be built.
func TestScanReadersCountOnlyWhatTheReaderSees(t *testing.T) {
	open := findingstest.Finding("r.open", api.FindingLevelHigh, "open", "pkg/a.go", 1)
	secret := findingstest.Finding("r.secret", api.FindingLevelCritical, "secret", "private/key.go", 2)
	flow := findingstest.Finding("r.flow", api.FindingLevelHigh, "flow", "pkg/a.go", 3)
	flow.Dataflow = &api.SecurityFindingDataflow{Intermediates: []api.SecurityFindingLocation{{URI: "private/x.go", StartLine: 1}}}
	scan := answerScan("scan-2", "pass-2", "opengrep", open, secret, flow)
	scan.TargetPaths = []string{"pkg/a.go", "private/key.go"}
	scan.Warnings = []api.ScanWarning{
		{Kind: api.ScanWarningRuleParseError, File: "pkg/a.go"}, {Kind: api.ScanWarningRuleParseError, File: "private/key.go"},
	}
	prov := answerProvider([]api.CodeScan{scan},
		answerPass{id: "pass-2", state: "settled", wanted: []string{"opengrep"}, scans: []api.CodeScan{scan}},
		answerPass{id: "pass-1", state: "settled", wanted: []string{"opengrep"}, scans: []api.CodeScan{answerScan("scan-1", "pass-1", "opengrep", flow)}},
	)
	prov.Coordinator.(*stubCoordinator).compareResp["scan-1->scan-2"] = &scanbase.Comparison{
		NewFindings: []api.SecurityFinding{open, secret}, PersistedFindings: []api.SecurityFinding{flow},
	}
	publicOnly := func(context.Context) (scanfindings.PathScope, error) {
		return scanfindings.PathScope{
			Readable:   func(rel string) bool { return !strings.HasPrefix(rel, "private/") },
			Restricted: true,
		}, nil
	}
	errFilter := errors.New("filter unavailable")
	broken := func(context.Context) (scanfindings.PathScope, error) { return scanfindings.PathScope{}, errFilter }

	run, err := runAccounting{scans: []api.CodeScan{scan}}.RunInventory(t.Context(), "", scanfindings.InventoryScope{
		RootPath: answerRoot, Readable: func(rel string) bool { return !strings.HasPrefix(rel, "private/") }, Restricted: true})
	testutil.FailErr(t, "public revision", err)
	whole, err := scanfindings.InventoryRevision([]api.CodeScan{scan})
	testutil.FailErr(t, "whole revision", err)
	const flags = "scope_complete, withheld, is_subtotal"
	for _, tc := range []struct{ name, sql, all, public string }{
		{"runs", "SELECT target_paths FROM scan_runs WHERE scan_id = 'scan-2'",
			`["pkg/a.go","private/key.go"]`, `["pkg/a.go"]`},
		{"findings", "SELECT rule_id FROM scan_findings WHERE scan_id = 'scan-2' ORDER BY rule_id",
			"r.flow\nr.open\nr.secret", "r.open"},
		{"findings unfiltered", "SELECT scan_id, rule_id FROM scan_findings ORDER BY scan_id, rule_id",
			"scan-1|r.flow\nscan-2|r.flow\nscan-2|r.open\nscan-2|r.secret", "scan-2|r.open"},
		{"groups", "SELECT rule_id, finding_count FROM scan_groups WHERE scan_id = 'scan-2' ORDER BY rule_id",
			"r.flow|1\nr.open|1\nr.secret|1", "r.open|1"},
		{"coverage", "SELECT path FROM scan_coverage WHERE scan_id = 'scan-2' ORDER BY path",
			"pkg/a.go\nprivate/key.go", "pkg/a.go"},
		{"totals", "SELECT severity, finding_count, " + flags + " FROM scan_totals('scan-2') WHERE finding_count > 0 ORDER BY severity",
			"critical|1|1|0|0\nhigh|2|1|0|0", "high|1|0|1|1"},
		{"totals for pass", "SELECT severity, finding_count, " + flags + " FROM scan_totals_for_pass('pass-2') WHERE finding_count > 0 ORDER BY severity",
			"critical|1|1|0|0\nhigh|2|1|0|0", "high|1|0|1|1"},
		{"comparison", "SELECT change_kind, rule_id, " + flags + " FROM scan_comparison('scan-2', 'scan-1') ORDER BY change_kind, rule_id",
			"new|r.open|1|0|0\nnew|r.secret|1|0|0\npersisted|r.flow|1|0|0", "new|r.open|0|1|1"},
		{"accounting", "SELECT count(*), max(scope_complete), max(withheld), max(is_subtotal) FROM scan_accounting('opengrep', 'REVISION')",
			"3|1|0|0", "1|0|1|1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for reader, want := range map[string]struct {
				readable  scanrecords.Readable
				revision  string
				wantRows  string
				wantError error
			}{
				"every path":       {allPaths, whole, tc.all, nil},
				"public paths":     {publicOnly, run.Revision, tc.public, nil},
				"no usable filter": {broken, whole, "", errFilter},
			} {
				got, err := runSQL(t.Context(), answerReaders(prov, want.readable), false, strings.ReplaceAll(tc.sql, "REVISION", want.revision))
				if want.wantError != nil {
					if err == nil || got != "" {
						t.Errorf("%s: rows %q err %v, want an error and no rows", reader, got, err)
					}
					continue
				}
				testutil.FailErr(t, reader, err)
				if got != want.wantRows {
					t.Errorf("%s:\ngot\n%s\nwant\n%s", reader, got, want.wantRows)
				}
			}
		})
	}
}

// Counts of a scan whose findings are no longer stored cannot be checked
// against the reader, so they never claim to be whole.
func TestCountsWithoutFindingsAreNeverWhole(t *testing.T) {
	pruned := answerScan("scan-1", "pass-1", "opengrep")
	pruned.DetailPrunedAt = "2026-12-22T01:00:00Z"
	pruned.FindingsCount = 3
	pruned.FindingsByLevel = map[string]int{"high": 3}
	readers := answerReaders(answerProvider(nil,
		answerPass{id: "pass-1", state: "settled", wanted: []string{"opengrep"}, scans: []api.CodeScan{pruned}}), allPaths)
	for _, fn := range []string{"scan_totals('scan-1')", "scan_totals_for_pass('pass-1')"} {
		got, err := runSQL(t.Context(), readers, false, "SELECT finding_count, scope_complete, is_subtotal FROM "+fn+" WHERE finding_count > 0")
		testutil.FailErr(t, fn, err)
		if got != "3|0|1" {
			t.Errorf("%s = %q, want a subtotal", fn, got)
		}
	}
}

// scan_status gives counts only once every wanted scanner has a result, and
// reports a pass still waiting for one as a gap.
func TestScanStatusHasNoCountsWithoutResults(t *testing.T) {
	done := answerScan("scan-done", "", "opengrep", findingstest.Finding("r", api.FindingLevelHigh, "m", "a.go", 1))
	failed := answerScan("scan-failed", "", "opengrep")
	failed.Status = api.CodeScanStatusFailed
	active := answerScan("scan-active", "", "gitleaks")
	active.Status = api.CodeScanStatusRunning
	pruned := answerScan("scan-pruned", "", "opengrep")
	pruned.DetailPrunedAt, pruned.FindingsCount, pruned.FindingsByLevel = "2026-12-22T01:00:00Z", 1, map[string]int{"high": 1}
	both := []string{"gitleaks", "opengrep"}
	readers := answerReaders(answerProvider(nil,
		answerPass{"pass-active", "running", both, []api.CodeScan{active, done}},
		answerPass{"pass-unstarted", "running", both, []api.CodeScan{done}},
		answerPass{"pass-failed", "settled", both[1:], []api.CodeScan{failed}},
		answerPass{"pass-pruned", "settled", both[1:], []api.CodeScan{pruned}},
		answerPass{"pass-done", "settled", both[1:], []api.CodeScan{done}},
	), allPaths)
	for _, tc := range []struct {
		where, want string
		incomplete  bool
	}{
		{"pass_id = 'pass-active'", "", true},
		{"pass_id = 'pass-unstarted'", "", true},
		{"pass_id = 'pass-failed'", "", true},
		{"pass_id = 'pass-pruned'", "", true},
		{"pass_id = 'pass-done'", "1", false},
		{"latest_attempt = 1", "", true},
	} {
		got, res, err := recordtest.Query(t.Context(), readers, true, "SELECT SUM(open_count) FROM scan_status WHERE "+tc.where)
		testutil.FailErr(t, tc.where, err)
		if got != tc.want || res.IncompleteEvidence != tc.incomplete {
			t.Errorf("%s: open findings %q incomplete %v, want %q %v", tc.where, got, res.IncompleteEvidence, tc.want, tc.incomplete)
		}
	}
}

// scan_groups and scan_status agree on how many findings are open.
func TestScanGroupsCountWhatScanStatusCounts(t *testing.T) {
	finding := func(rule string, line int) api.SecurityFinding {
		return findingstest.Finding(rule, api.FindingLevelHigh, rule, "a.go", line)
	}
	scan := answerScan("scan-1", "pass-1", "opengrep",
		finding("r.mixed", 1), disposed(finding("r.mixed", 2), api.FindingDispositionFP),
		disposed(finding("r.false", 3), api.FindingDispositionFP),
		disposed(finding("r.accepted", 4), api.FindingDispositionAcceptedRisk),
		finding("r.open", 5),
	)
	readers := answerReaders(answerProvider(nil,
		answerPass{id: "pass-1", state: "settled", wanted: []string{"opengrep"}, scans: []api.CodeScan{scan}}), allPaths)
	groups, err := runSQL(t.Context(), readers, false, "SELECT rule_id, state, finding_count FROM scan_groups ORDER BY rule_id")
	testutil.FailErr(t, "groups", err)
	want := strings.Join([]string{
		"r.accepted|" + string(api.FindingDispositionAcceptedRisk) + "|1", "r.false|" + string(api.FindingDispositionFP) + "|1",
		"r.mixed|open|1", "r.open|open|1"}, "\n")
	if groups != want {
		t.Errorf("groups:\n%s\nwant\n%s", groups, want)
	}
	inGroups, err := runSQL(t.Context(), readers, false, "SELECT SUM(finding_count) FROM scan_groups WHERE state = 'open'")
	testutil.FailErr(t, "open in groups", err)
	inStatus, err := runSQL(t.Context(), readers, true, "SELECT SUM(open_count) FROM scan_status")
	testutil.FailErr(t, "open in status", err)
	if inGroups != inStatus {
		t.Errorf("scan_groups counts %s open findings, scan_status %s", inGroups, inStatus)
	}
}

// A group id and revision read from scan_groups are what scan_accounting()
// takes, whatever other scans the root has and however the read is pinned.
func TestScanGroupsFeedScanAccounting(t *testing.T) {
	group := func(rule string) api.SecurityFinding {
		return findingstest.Finding(rule, api.FindingLevelHigh, rule, "a.go", 1)
	}
	run := []api.CodeScan{answerScan("scan-run-1", "pass-run", "opengrep", group("r.1"), group("r.2")), answerScan("scan-run-2", "pass-run", "gitleaks", group("r.3"))}
	var others []api.CodeScan
	for _, rule := range []string{"r.4", "r.5", "r.6", "r.7", "r.8"} {
		others = append(others, answerScan("scan-"+rule, "pass-other", "opengrep", group(rule), group("r.1")))
	}
	readers := answerReaders(answerProvider(run,
		answerPass{id: "pass-other", state: "settled", scans: others},
		answerPass{id: "pass-run", state: "settled", scans: run},
	), allPaths)
	relation, ok := recordrelations.Lookup("scan_accounting")
	if !ok {
		t.Fatal("scan_accounting is not in the catalog")
	}
	example, err := runSQL(t.Context(), readers, false, "SELECT SUM(selected) FROM ("+relation.Example()+")")
	testutil.FailErr(t, "the taught query", err)
	if example != "1" {
		t.Errorf("the taught query selected %q groups, want 1", example)
	}
	for _, s := range slices.Concat(run, others) {
		pinned, err := runSQL(t.Context(), readers, false, "SELECT group_id, inventory_revision FROM scan_groups WHERE scan_id = '"+s.ID+"' ORDER BY group_id")
		testutil.FailErr(t, "pinned "+s.ID, err)
		free, err := runSQL(t.Context(), readers, false, "SELECT group_id, inventory_revision FROM scan_groups WHERE scan_id || '' = '"+s.ID+"' ORDER BY group_id")
		testutil.FailErr(t, "unpinned "+s.ID, err)
		if pinned != free {
			t.Errorf("%s: pinned\n%s\nunpinned\n%s", s.ID, pinned, free)
		}
		for line := range strings.Lines(pinned) {
			id, revision, _ := strings.Cut(strings.TrimSpace(line), "|")
			if inRun := strings.HasPrefix(s.ID, "scan-run-"); (revision != "") != inRun {
				t.Errorf("%s group %s revision %q, in the run %v", s.ID, id, revision, inRun)
			}
			if revision == "" {
				continue
			}
			selected, err := runSQL(t.Context(), readers, false, "SELECT group_id FROM scan_accounting('"+id+"', '"+revision+"') WHERE selected = 1")
			testutil.FailErr(t, "account for "+id, err)
			if selected != id {
				t.Errorf("scan_accounting selected %q for %s", selected, id)
			}
		}
	}
}

func TestScanTotalsForPassWithoutFrozenRootStaysIncomplete(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "unrooted-pass.db")
	store := scanbase.NewSQLStore(sqlDB)
	rootDir, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "canonical rootDir", err)

	t0 := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	testutil.FailErr(t, "insert pass without frozen roots", store.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID:            "pass-unrooted",
		CanonicalPath: rootDir,
		Scanners:      []string{"opengrep"},
		Trigger:       api.ScanTriggerManual,
		RequestedAt:   t0,
		StartOrder:    1,
	}))
	testutil.FailErr(t, "mark pass started", store.FullPasses.MarkFullPassStarted(ctx, "pass-unrooted", t0.Add(time.Second)))

	finding := findingstest.Finding("r.high", api.FindingLevelHigh, "high finding", "a.go", 1)
	testutil.FailErr(t, "insert scan", store.Runs.Insert(ctx, api.CodeScan{
		ID:                   "scan-unrooted",
		CanonicalPath:        rootDir,
		Categories:           []api.ScanCategory{api.ScanCategorySAST},
		ScannerID:            "opengrep",
		AssessmentID:         "pass-unrooted",
		TargetKind:           api.ScanTargetFull,
		SourceSnapshotID:     "snap-1",
		SourceCaptureQuality: "exact",
		SourceAdmissionMode:  "scope",
		FingerprintScheme:    api.ScanFingerprintScheme,
		ExecutionFingerprint: "exec-1",
		Status:               api.CodeScanStatusPending,
		CreatedAt:            t0.Add(2 * time.Second),
		Trigger:              api.ScanTriggerManual,
	}, nil, ""))
	claimed, err := store.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	if claimed == nil {
		t.Fatal("expected pending scan to be claimed")
	}
	_, err = store.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
		FindingsCount: 1,
		Findings:      []api.SecurityFinding{finding},
	})
	testutil.FailErr(t, "mark scan complete", err)
	testutil.FailErr(t, "bind pass scan", store.FullPasses.BindFullPassScan(ctx, "pass-unrooted", "scan-unrooted"))

	prov := &scanrecords.Provider{Passes: store.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scanrecords.RootScope{
		Readable: allPaths, ProjectID: "proj-a", RootID: "root-a", RootIncarnation: "inc-1",
		CanonicalPath: rootDir, Audience: "coord",
	}, "sess-1")

	rows, incomplete, err := readers.ScanTotalsForPass(ctx, recordrelations.Request{
		Equal: map[string]any{"pass_id": "pass-unrooted"},
	})
	testutil.FailErr(t, "ScanTotalsForPass", err)
	if len(rows) == 0 {
		t.Fatal("expected scan rows and counts for upgraded pass without frozen roots")
	}
	highCount := int64(0)
	for _, r := range rows {
		if r.ScopeComplete != 0 {
			t.Fatalf("row %+v has ScopeComplete=%d, want 0 for pass without frozen roots", r, r.ScopeComplete)
		}
		if r.IsSubtotal != 1 {
			t.Fatalf("row %+v has IsSubtotal=%d, want 1 for pass without frozen roots", r, r.IsSubtotal)
		}
		if r.Severity != nil && *r.Severity == "high" {
			highCount += r.FindingCount
		}
	}
	if highCount != 1 {
		t.Fatalf("high finding count = %d, want 1 (rows=%+v)", highCount, rows)
	}
	hasUnrecorded := slices.ContainsFunc(incomplete, func(n recordrelations.Incomplete) bool {
		return n.Reason == recordrelations.ReasonUnrecordedHistory
	})
	if !hasUnrecorded {
		t.Fatalf("incomplete = %+v, want %q note", incomplete, recordrelations.ReasonUnrecordedHistory)
	}
}

// A statement that names an earlier inventory gets the rows of the current one,
// marked incomplete with the revision to ask for.
func TestScanAccountingOfAMovedInventoryIsIncomplete(t *testing.T) {
	run := []api.CodeScan{answerScan("scan-run", "pass-run", "opengrep", findingstest.Finding("r.1", api.FindingLevelHigh, "r.1", "a.go", 1))}
	readers := answerReaders(answerProvider(run, answerPass{id: "pass-run", state: "settled", scans: run}), allPaths)
	inventory, err := runAccounting{scans: run}.RunInventory(t.Context(), "", scanfindings.InventoryScope{})
	testutil.FailErr(t, "inventory", err)
	for _, tc := range []struct {
		revision string
		want     []recordrelations.Incomplete
	}{
		{inventory.Revision, nil},
		{"earlier", []recordrelations.Incomplete{{Reason: recordrelations.ReasonInventoryRevisionMoved, Subject: inventory.Revision, Count: 1}}},
	} {
		rows, gaps, err := readers.ScanAccounting(t.Context(), recordrelations.Request{Equal: map[string]any{"selector": "", "inventory_revision": tc.revision}})
		testutil.FailErr(t, "account at "+tc.revision, err)
		if len(rows) != 1 || !slices.Equal(gaps, tc.want) {
			t.Errorf("revision %q: %d rows, gaps %+v, want 1 row and %+v", tc.revision, len(rows), gaps, tc.want)
		}
	}
}

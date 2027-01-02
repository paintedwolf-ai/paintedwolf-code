package execution

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanfixtures "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

// coverageCase is one way a scan that reports nothing can have ended.
type coverageCase struct {
	target    api.ScanTargetKind
	admission sourcesnapshot.AdmissionMode
	gap       api.ScanWarningKind
	gapFile   string
	// named reports that the scanner lists the files it read.
	named bool
	// spanning reports that the finding also lies in d.go, which no scan of
	// named files is given.
	spanning bool
}

func (c coverageCase) String() string {
	return fmt.Sprintf("%s/%s/%s@%s/named=%t/spanning=%t", c.target, c.admission, c.gap, c.gapFile, c.named, c.spanning)
}

// provesAbsent states the rule for a finding in a.go: the scan read all it was
// given, or it names a.go as read and no gap can touch that file. A finding that
// is also in d.go needs a scan of everything.
func (c coverageCase) provesAbsent() bool {
	if c.spanning {
		return c.gap == "" && c.target == api.ScanTargetFull && c.admission == sourcesnapshot.AdmissionScope
	}
	if c.gap == "" && (c.target == api.ScanTargetPaths || c.admission == sourcesnapshot.AdmissionScope) {
		return true
	}
	return c.named && c.gapFile != "a.go" && (c.gap == "" || c.gapFile != "") && c.gap != api.ScanWarningRuleParseError
}

func (c coverageCase) result() *scanoutput.Result {
	result := &scanoutput.Result{}
	if c.named {
		result.ScannedPaths = []string{"a.go", "b.go"}
	}
	if c.gap != "" {
		result.Warnings = []api.ScanWarning{{Kind: c.gap, File: c.gapFile, Message: "gap"}}
	}
	return result
}

func coverageCases() []coverageCase {
	var out []coverageCase
	for _, target := range []api.ScanTargetKind{api.ScanTargetFull, api.ScanTargetPaths} {
		for _, admission := range []sourcesnapshot.AdmissionMode{sourcesnapshot.AdmissionScope, sourcesnapshot.AdmissionScopeBounded} {
			for _, kind := range [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}} {
				named, spanning := kind[0], kind[1]
				out = append(out, coverageCase{target: target, admission: admission, named: named, spanning: spanning})
				for _, gap := range []api.ScanWarningKind{
					api.ScanWarningRuleParseError, api.ScanWarningFilePartialParse, api.ScanWarningFilePartialSemantics,
					api.ScanWarningTargetUnscanned, api.ScanWarningSourceMoved, api.ScanWarningRunUnfinished,
				} {
					for _, file := range []string{"", "a.go", "b.go"} {
						out = append(out, coverageCase{target: target, admission: admission, named: named, spanning: spanning, gap: gap, gapFile: file})
					}
				}
			}
		}
	}
	return out
}

// historySeries records scans the way the runner does and collects the notes.
type historySeries struct {
	t      *testing.T
	root   string
	store  *scanbase.SQLStore
	runner *Runner
	notes  map[string][2]int
	// rule is the finding to check, base the scan that scans of named files follow.
	rule, base string
}

func newHistorySeries(t *testing.T) *historySeries {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	series := &historySeries{t: t, root: root, store: store, notes: map[string][2]int{}, rule: "rule-a", base: "first"}
	series.runner = &Runner{reads: store.Reads, runs: store.Runs, findings: store.Findings, ignores: store.Ignores}
	series.runner.OnDelta = func(_ context.Context, scan api.CodeScan, delta DeltaAttribution) {
		series.notes[scan.ID] = [2]int{
			len(delta.IntroducedByEdits) + len(delta.NewlyRecorded), len(delta.FixedByEdits) + len(delta.Cleared),
		}
	}
	return series
}

func (s *historySeries) record(id string, target api.ScanTargetKind, admission sourcesnapshot.AdmissionMode, result *scanoutput.Result) api.CodeScan {
	s.t.Helper()
	job := authorityScan(id, "assessment-"+id, s.root, "snapshot-"+id, "sast", target, nil)
	job.ExecutionFingerprint, job.SourceAdmissionMode = "execution-1", string(admission)
	baseSnapshot := ""
	if target == api.ScanTargetPaths {
		baseSnapshot = "snapshot-" + s.base
	}
	testutil.FailErr(s.t, "insert scan", s.store.Runs.Insert(s.t.Context(), job, []string{"a.go", "b.go"}, baseSnapshot))
	claimed, err := s.store.Runs.ClaimNext(s.t.Context())
	testutil.FailErr(s.t, "claim scan", err)
	result.FindingsCount = len(result.Findings)
	if _, err := s.store.Runs.MarkComplete(s.t.Context(), claimed, result); err != nil {
		testutil.FailErr(s.t, "complete scan", err)
	}
	completed, err := s.store.Reads.Get(s.t.Context(), id)
	testutil.FailErr(s.t, "read scan", err)
	s.runner.recordFindingHistory(s.t.Context(), completed, result)
	return *completed
}

// check compares everything that tells of the finding after one scan.
func (s *historySeries) check(step, id string, state api.FindingLedgerState, introduced, fixed, noteIntroduced, noteFixed int) {
	s.t.Helper()
	if got := ledgerStates(s.t, s.store, s.root)[s.rule]; got != state {
		s.t.Errorf("%s: ledger state %s, want %s", step, got, state)
	}
	gotIntroduced, gotFixed, err := s.store.Findings.FindingChangesSince(s.t.Context(), s.root, time.Time{})
	testutil.FailErr(s.t, "count changes", err)
	if gotIntroduced != introduced || gotFixed != fixed {
		s.t.Errorf("%s: %d introduced and %d fixed counted, want %d and %d", step, gotIntroduced, gotFixed, introduced, fixed)
	}
	listed, err := s.store.Findings.FixedFindingsSince(s.t.Context(), s.root, "sast", time.Time{})
	testutil.FailErr(s.t, "list fixed", err)
	if len(listed) != fixed {
		s.t.Errorf("%s: %d findings listed as fixed, want %d", step, len(listed), fixed)
	}
	if note := s.notes[id]; note != [2]int{noteIntroduced, noteFixed} {
		s.t.Errorf("%s: the note names %d introduced and %d fixed, want %d and %d", step, note[0], note[1], noteIntroduced, noteFixed)
	}
}

func (s *historySeries) reusable(scan api.CodeScan) bool {
	s.t.Helper()
	var key string
	testutil.FailErr(s.t, "read reuse key", s.store.DB().QueryRowContext(s.t.Context(), `SELECT reuse_key FROM code_scans WHERE id = ?`, scan.ID).Scan(&key))
	found, err := s.store.Reads.FindReusableByPathScanner(s.t.Context(), s.root, scan.SourceSnapshotID, "sast", key)
	testutil.FailErr(s.t, "find reusable scan", err)
	return found != nil
}

// A finding counts as fixed in the ledger, the events, the count, the list and
// the note exactly when the scan proves it gone, and a scan that another run
// would complete never answers for a new request.
func TestAbsenceIsAFixOnlyWhereTheScanProvesIt(t *testing.T) {
	present := func(tc coverageCase) *scanoutput.Result {
		finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
		if tc.spanning {
			finding.Locations = append(finding.Locations, api.SecurityFindingLocation{URI: "d.go", StartLine: 1})
		}
		return &scanoutput.Result{Findings: []api.SecurityFinding{finding}, ScannedPaths: []string{"a.go", "b.go"}}
	}
	retryable := []api.ScanWarningKind{api.ScanWarningSourceMoved, api.ScanWarningRunUnfinished}
	for _, tc := range coverageCases() {
		t.Run(tc.String(), func(t *testing.T) {
			t.Parallel()
			series := newHistorySeries(t)
			series.record("first", api.ScanTargetFull, sourcesnapshot.AdmissionScope, present(tc))
			series.check("introduced", "first", api.FindingLedgerOpen, 1, 0, 1, 0)

			silent := series.record("silent", tc.target, tc.admission, tc.result())
			proven := tc.provesAbsent()
			state, fixed := api.FindingLedgerNotObserved, 0
			switch {
			case proven:
				state, fixed = api.FindingLedgerFixed, 1
			case tc.spanning && tc.target == api.ScanTargetPaths:
				// The findings of the base stay where the scan did not look.
				state = api.FindingLedgerOpen
			}
			series.check("not reported", "silent", state, 1, fixed, 0, fixed)
			if want := !slices.Contains(retryable, tc.gap); series.reusable(silent) != want {
				t.Errorf("the silent scan answers a new request: %t, want %t", !want, want)
			}

			series.record("again", api.ScanTargetFull, sourcesnapshot.AdmissionScope, present(tc))
			if proven {
				series.check("reported again", "again", api.FindingLedgerReopened, 2, 1, 1, 0)
			} else {
				series.check("reported again", "again", api.FindingLedgerOpen, 1, 0, 0, 0)
			}

			series.record("clean", api.ScanTargetFull, sourcesnapshot.AdmissionScope, &scanoutput.Result{})
			series.check("proven gone", "clean", api.FindingLedgerFixed, 1+fixed, 1+fixed, 0, 1)
		})
	}
}

// A finding that one scan left open stays open until its every file was read:
// neither the next scan of one file nor the stored row calls it fixed.
func TestAnUnseenFindingNeedsAllItsFiles(t *testing.T) {
	series := newHistorySeries(t)
	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	finding.Locations = append(finding.Locations, api.SecurityFindingLocation{URI: "d.go", StartLine: 1})
	series.record("first", api.ScanTargetFull, sourcesnapshot.AdmissionScope, &scanoutput.Result{Findings: []api.SecurityFinding{finding}})
	series.record("bounded", api.ScanTargetFull, sourcesnapshot.AdmissionScopeBounded, &scanoutput.Result{})
	series.base = "bounded"
	series.record("named", api.ScanTargetPaths, sourcesnapshot.AdmissionScope, &scanoutput.Result{ScannedPaths: []string{"a.go", "b.go"}})
	series.check("a.go is clean", "named", api.FindingLedgerNotObserved, 1, 0, 0, 0)

	scan := &api.CodeScan{
		ID: "named", CanonicalPath: series.root, ScannerID: "sast", ExecutionFingerprint: "execution-1",
		TargetKind: api.ScanTargetPaths, CoverageStatus: api.ScanCoverageComplete,
	}
	testutil.FailErr(t, "record the unseen finding", series.store.Findings.RecordFindingHistory(t.Context(), scan, scanbase.FindingHistory{Unseen: []api.SecurityFinding{finding}}, time.Now()))
	absent, err := series.store.Findings.AbsentFindings(t.Context(), series.root, "sast")
	testutil.FailErr(t, "read absent findings", err)
	if row, ok := absent[scanbase.FindingIdentity(finding)]; !ok || row.Proven {
		t.Errorf("absent finding = %+v, want it unproven", row)
	}
	series.check("recorded as unseen", "named", api.FindingLedgerNotObserved, 1, 0, 0, 0)
}

// Two lock files share one finding. Repairing one of them fixes nothing until
// the other is repaired too, and the stored findings keep it.
func TestASharedFindingOutlivesTheRepairOfOneFile(t *testing.T) {
	series := newHistorySeries(t)
	in := func(file string) api.SecurityFinding {
		return scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID: "sast", RuleID: "osv:CVE-1", Level: api.FindingLevelHigh, Message: "m", Kind: api.FindingKindSCA,
			Locations: []api.SecurityFindingLocation{{URI: file}},
			Advisory:  &api.AdvisoryRef{OSVID: "CVE-1", Package: &api.AdvisoryPackageRef{Name: "p", Version: "1", Ecosystem: "npm"}},
		})
	}
	both := scanfindings.MergeByAdvisory([]api.SecurityFinding{in("a.go"), in("d.go")})
	if len(both) != 1 {
		t.Fatalf("one package in two files = %d findings", len(both))
	}
	series.rule = both[0].RuleID
	series.record("first", api.ScanTargetFull, sourcesnapshot.AdmissionScope, &scanoutput.Result{Findings: both})
	for id, found := range map[string][]api.SecurityFinding{"repaired": nil, "still there": {in("a.go")}} {
		scan := series.record(id, api.ScanTargetPaths, sourcesnapshot.AdmissionScope, &scanoutput.Result{Findings: found, ScannedPaths: []string{"a.go", "b.go"}})
		if len(scan.Findings) != 1 || !slices.Equal(scanbase.FindingFiles(scan.Findings[0]), []string{"a.go", "d.go"}) {
			t.Errorf("%s: stored findings = %+v, want the one of both files", id, scan.Findings)
		}
		series.check(id, id, api.FindingLedgerOpen, 1, 0, 0, 0)
	}
}

// Whatever keeps a.go from being read in full, its base finding is in no count
// of the comparison, and the comparison names the file or says it has no answer.
func TestComparisonAndLedgerAgreeOnWhatIsFixed(t *testing.T) {
	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	for _, tc := range coverageCases() {
		if tc.target != api.ScanTargetPaths || tc.spanning {
			continue
		}
		t.Run(tc.String(), func(t *testing.T) {
			t.Parallel()
			result := tc.result()
			job := &api.CodeScan{TargetKind: tc.target, TargetPaths: []string{"a.go", "b.go"}, SourceCaptureQuality: string(sourcesnapshot.CaptureExact)}
			coverage := scanoutput.CoverageForResult(result, job.SourceCaptureQuality, string(tc.admission))
			absence := scanbase.AbsenceOf(job, coverage, filesReadInFull(job, result))
			delta := diffFindings([]api.SecurityFinding{finding}, nil, absence)
			fixed := len(delta.Fixed) == 1
			if fixed != tc.provesAbsent() || delta.Persisted != 0 {
				t.Errorf("%d fixed and %d persisted, want a fix: %t", len(delta.Fixed), delta.Persisted, tc.provesAbsent())
			}
			if named := slices.Equal(delta.Unread, []string{"a.go"}); named == fixed {
				t.Errorf("files left open = %v with a fix: %t", delta.Unread, fixed)
			}
		})
	}
}

// A folder is scanned again while the capture cannot read one of its files. The
// readable file's finding is fixed; the other's is in no count and stays open.
func TestAFileTheCaptureCouldNotReadFixesNothing(t *testing.T) {
	store := scanbase.NewSQLStore(testdbfixture.Open(t, "scan.db"))
	snapshots := snapshottest.Open(t, store.DB(), t.TempDir())
	root := ledgerRoot(t)
	for _, file := range []string{"pkg/a.go", "pkg/b.go"} {
		writeScanSource(t, root, file, "package pkg\n")
	}
	findings := map[string]api.SecurityFinding{}
	for rule, file := range map[string]string{"rule-a": "pkg/a.go", "rule-b": "pkg/b.go"} {
		findings[file] = findingstest.Finding(rule, api.FindingLevelHigh, rule, file, 1)
	}
	runner := &Runner{
		reads: store.Reads, runs: store.Runs, findings: store.Findings, ignores: store.Ignores,
		Snapshots: snapshots, Broker: backgroundwork.Process(), DataDir: t.TempDir(),
		Registry: &scanfixtures.MockRegistry{Scanner: pathScanner(func(files []string) *scanoutput.Result {
			return &scanoutput.Result{ScannedPaths: files, Findings: []api.SecurityFinding{findings["pkg/a.go"], findings["pkg/b.go"]}}
		})},
	}
	run := func(id string, target api.ScanTargetKind, base string) *api.CodeScan {
		t.Helper()
		snapshot, err := snapshots.EnsurePath(t.Context(), root, sourcesnapshot.VerifyContent)
		testutil.FailErr(t, "capture source", err)
		job := api.CodeScan{
			ID: id, CanonicalPath: root, Status: api.CodeScanStatusPending, ScannerID: "mock-scanner", SourceSnapshotID: snapshot.ID,
			TargetKind: target, SourceCaptureQuality: string(sourcesnapshot.CaptureExact), SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			Categories: []api.ScanCategory{api.ScanCategorySecurity},
		}
		var targets []string
		if target == api.ScanTargetPaths {
			targets = []string{"pkg"}
		}
		testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), job, targets, base))
		claimed, err := store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim scan", err)
		runner.execute(t.Context(), claimed)
		scan, err := store.Reads.Get(t.Context(), id)
		testutil.FailErr(t, "read scan", err)
		if scan.Status != api.CodeScanStatusComplete {
			t.Fatalf("scan %s = %s: %s", id, scan.Status, scan.Error)
		}
		return scan
	}
	first := run("first", api.ScanTargetFull, "")
	testutil.FailErr(t, "lock file", os.Chmod(filepath.Join(root, "pkg", "b.go"), 0))
	writeScanSource(t, root, "pkg/a.go", "package pkg // repaired\n")
	runner.Registry.(*scanfixtures.MockRegistry).Scanner = pathScanner(func(files []string) *scanoutput.Result {
		result := &scanoutput.Result{ScannedPaths: files}
		// The base generation has both files, the new one only the readable one.
		if slices.Contains(files, "pkg/b.go") {
			result.Findings = []api.SecurityFinding{findings["pkg/a.go"], findings["pkg/b.go"]}
		}
		return result
	})
	second := run("second", api.ScanTargetPaths, first.SourceSnapshotID)
	if second.Delta == nil || second.Delta.Counts == nil {
		t.Fatalf("comparison = %+v, want counts for the file that was read", second.Delta)
	}
	if got := *second.Delta.Counts; got != (api.ScanDeltaCounts{Fixed: 1}) {
		t.Errorf("counts = %+v, want only the repaired finding", got)
	}
	if !slices.Equal(second.Delta.UnavailablePaths, []string{"pkg/b.go"}) {
		t.Errorf("files left open = %v", second.Delta.UnavailablePaths)
	}
	fixed, err := store.Findings.FixedFindingsSince(t.Context(), root, "mock-scanner", time.Time{})
	testutil.FailErr(t, "list fixed", err)
	if len(fixed) != 1 || fixed[0].RuleID != "rule-a" {
		t.Errorf("fixed findings = %+v, want only that of the readable file", fixed)
	}
}

// pathScanner answers for the files it was given.
type pathScanner func(files []string) *scanoutput.Result

func (pathScanner) ID() string { return "mock-scanner" }

func (pathScanner) Categories() []api.ScanCategory {
	return []api.ScanCategory{api.ScanCategorySecurity}
}

func (s pathScanner) Run(_ context.Context, req scanbase.ScanRequest) (*scanoutput.Result, error) {
	files := make([]string, 0, len(req.Paths))
	for _, path := range req.Paths {
		rel, err := filepath.Rel(req.ProjectDir, path)
		if err != nil {
			return nil, err
		}
		files = append(files, filepath.ToSlash(rel))
	}
	return s(files), nil
}

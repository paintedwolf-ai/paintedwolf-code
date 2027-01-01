package execution

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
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
}

func (c coverageCase) String() string {
	return fmt.Sprintf("%s/%s/%s@%s/named=%t", c.target, c.admission, c.gap, c.gapFile, c.named)
}

// provesAbsent states the rule for a finding in a.go: the scan read all it was
// given, or it names a.go as read and no gap can touch that file.
func (c coverageCase) provesAbsent() bool {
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
			for _, named := range []bool{false, true} {
				out = append(out, coverageCase{target: target, admission: admission, named: named})
				for _, gap := range []api.ScanWarningKind{
					api.ScanWarningRuleParseError, api.ScanWarningFilePartialParse, api.ScanWarningFilePartialSemantics,
					api.ScanWarningTargetUnscanned, api.ScanWarningSourceMoved, api.ScanWarningRunUnfinished,
				} {
					for _, file := range []string{"", "a.go", "b.go"} {
						out = append(out, coverageCase{target: target, admission: admission, named: named, gap: gap, gapFile: file})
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
}

func newHistorySeries(t *testing.T) *historySeries {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	series := &historySeries{t: t, root: root, store: store, notes: map[string][2]int{}}
	series.runner = &Runner{reads: store.Reads, runs: store.Runs, findings: store.Findings, ignores: store.Ignores, database: store.DB()}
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
		baseSnapshot = "snapshot-first"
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
	if got := ledgerStates(s.t, s.store, s.root)["rule-a"]; got != state {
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
	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "a", "a.go", 1)
	present := func() *scanoutput.Result {
		return &scanoutput.Result{Findings: []api.SecurityFinding{finding}, ScannedPaths: []string{"a.go", "b.go"}}
	}
	retryable := []api.ScanWarningKind{api.ScanWarningSourceMoved, api.ScanWarningRunUnfinished}
	for _, tc := range coverageCases() {
		t.Run(tc.String(), func(t *testing.T) {
			t.Parallel()
			series := newHistorySeries(t)
			series.record("first", api.ScanTargetFull, sourcesnapshot.AdmissionScope, present())
			series.check("introduced", "first", api.FindingLedgerOpen, 1, 0, 1, 0)

			silent := series.record("silent", tc.target, tc.admission, tc.result())
			proven := tc.provesAbsent()
			state, fixed := api.FindingLedgerNotObserved, 0
			if proven {
				state, fixed = api.FindingLedgerFixed, 1
			}
			series.check("not reported", "silent", state, 1, fixed, 0, fixed)
			if want := !slices.Contains(retryable, tc.gap); series.reusable(silent) != want {
				t.Errorf("the silent scan answers a new request: %t, want %t", !want, want)
			}

			series.record("again", api.ScanTargetFull, sourcesnapshot.AdmissionScope, present())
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

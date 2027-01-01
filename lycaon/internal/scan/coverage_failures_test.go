package scan

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestScanRecoveryRequiresSameScannerAndFullTarget(t *testing.T) {
	failed := scanAt("failed", "sast", time.Unix(1, 0), api.CodeScanStatusFailed, api.ScanCoveragePartial)
	retry := scanAt("retry", "sast", time.Unix(2, 0), api.CodeScanStatusComplete, api.ScanCoveragePartial)
	retry.TargetKind = api.ScanTargetPaths
	retry.TargetPaths = []string{"a.go"}
	if len(UnrecoveredScans([]api.CodeScan{failed, retry})) != 1 {
		t.Fatal("delta erased a failed full scan")
	}
	failed.TargetKind = api.ScanTargetPaths
	failed.TargetPaths = []string{"a.go", "b.go"}
	if len(UnrecoveredScans([]api.CodeScan{failed, retry})) != 1 {
		t.Fatal("partial retry erased missing targets")
	}
	retry.TargetPaths = append(retry.TargetPaths, "b.go")
	if len(UnrecoveredScans([]api.CodeScan{failed, retry})) != 0 {
		t.Fatal("successful retry left a permanent failure")
	}
	retry.ScannerID = "secrets"
	if len(UnrecoveredScans([]api.CodeScan{failed, retry})) != 1 {
		t.Fatal("another scanner erased failure")
	}
}

// What a scan still owes, for each of its states, each scan that can answer for
// it and a later complete scan or none.
func TestWhatEachScanOwes(t *testing.T) {
	const complete, failed = api.CodeScanStatusComplete, api.CodeScanStatusFailed
	at := func(id string, hour int64, status api.CodeScanStatus) api.CodeScan {
		return scanAt(id, "sast", time.Unix(hour, 0), status, "")
	}
	const none, older, newer, itselfFailed, twoSteps, circle, unlisted = "none", "older", "newer", "itself failed", "two steps", "circle", "not listed"
	between := at("between", 2, api.CodeScanStatusSuperseded)
	between.ReplacementScanID = "answer"
	back := at("answer", 2, api.CodeScanStatusSuperseded)
	back.ReplacementScanID = "asked"
	for how, replacements := range map[string][]api.CodeScan{
		none: nil, older: {at("answer", 1, complete)}, newer: {at("answer", 4, complete)}, itselfFailed: {at("answer", 1, failed)},
		twoSteps: {between, at("answer", 1, failed)}, circle: {back}, unlisted: nil,
	} {
		for _, status := range api.AllCodeScanStatusValues() {
			for _, repaired := range []bool{false, true} {
				asked := at("asked", 3, status)
				if how != none {
					asked.ReplacementScanID = "answer"
				}
				if how == twoSteps {
					asked.ReplacementScanID = "between"
				}
				scans := append([]api.CodeScan{asked}, replacements...)
				if repaired {
					scans = append(scans, at("later", 9, complete))
				}
				var want []string
				if !repaired && status != complete {
					if how == none || how == circle || how == unlisted {
						want = append(want, "asked")
					}
					if how == itselfFailed || how == twoSteps || how == circle {
						want = append(want, "answer")
					}
				}
				var got []string
				for _, s := range UnrecoveredScans(scans) {
					got = append(got, s.ID)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s, replacement %s, scanned again %t: %v owe a result, want %v", status, how, repaired, got, want)
				}
			}
		}
	}
}

func TestRunThatEndedEarlyIsAFailedScanUntilOneFinishes(t *testing.T) {
	early := scanAt("early", "sast", time.Unix(1, 0), api.CodeScanStatusComplete, api.ScanCoveragePartial, api.ScanWarning{Kind: api.ScanWarningRunUnfinished})
	again := scanAt("again", "sast", time.Unix(2, 0), api.CodeScanStatusComplete, api.ScanCoveragePartial, api.ScanWarning{Kind: api.ScanWarningRunUnfinished})
	finished := scanAt("finished", "sast", time.Unix(3, 0), api.CodeScanStatusComplete, api.ScanCoverageComplete)
	if got := UnrecoveredScans([]api.CodeScan{early, again}); len(got) != 2 {
		t.Fatalf("%d failed scans, want both", len(got))
	}
	if got := UnrecoveredScans([]api.CodeScan{early, again, finished}); len(got) != 0 {
		t.Fatalf("%d failed scans after a finished one", len(got))
	}
	if gap := RunCoverageGaps([]api.CodeScan{early})[0]; gap.Open() || gap.Standing != 0 {
		t.Fatalf("an early end also counts as %+v", gap)
	}
}

func TestPathlessSourceFailureNeedsFullRecovery(t *testing.T) {
	old := scanAt("old", "sast", time.Unix(1, 0), api.CodeScanStatusComplete, api.ScanCoveragePartial, api.ScanWarning{Kind: api.ScanWarningSourceMoved})
	retry := scanAt("retry", "sast", time.Unix(2, 0), api.CodeScanStatusComplete, api.ScanCoverageComplete)
	retry.TargetKind = api.ScanTargetPaths
	retry.TargetPaths = []string{"a.go"}
	if !RunCoverageGaps([]api.CodeScan{old, retry})[0].Open() {
		t.Fatal("unknown source gap disappeared")
	}
	retry.TargetKind = ""
	if RunCoverageGaps([]api.CodeScan{old, retry})[0].Open() {
		t.Fatal("full recovery not credited")
	}
}

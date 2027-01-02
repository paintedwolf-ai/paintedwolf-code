package execution

import (
	"context"
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

// readAll is the absence of a scan that read everything.
func readAll() scanbase.Absence {
	return scanbase.AbsenceOf(&api.CodeScan{TargetKind: api.ScanTargetFull}, api.ScanCoverageComplete, nil)
}

func TestDiffFindingsMatchesByIdentityThenByShape(t *testing.T) {
	keep := findingstest.Finding("rule-keep", api.FindingLevelHigh, "keep", "a.go", 3)
	movedBefore := findingstest.Finding("rule-moved", api.FindingLevelHigh, "moved", "a.go", 10)
	movedAfter := findingstest.Finding("rule-moved", api.FindingLevelHigh, "moved", "a.go", 14)
	movedAfter.Message = movedBefore.Message
	gone := findingstest.Finding("rule-gone", api.FindingLevelMedium, "gone", "a.go", 20)
	fresh := findingstest.Finding("rule-fresh", api.FindingLevelCritical, "fresh", "a.go", 30)

	delta := diffFindings(
		[]api.SecurityFinding{keep, movedBefore, gone},
		[]api.SecurityFinding{keep, movedAfter, fresh},
		readAll(),
	)
	if delta.Persisted != 2 {
		t.Fatalf("persisted = %d, want the kept finding and the moved one", delta.Persisted)
	}
	if len(delta.Introduced) != 1 || delta.Introduced[0].RuleID != "rule-fresh" {
		t.Fatalf("introduced = %+v, want only rule-fresh", delta.Introduced)
	}
	if len(delta.Fixed) != 1 || delta.Fixed[0].RuleID != "rule-gone" {
		t.Fatalf("fixed = %+v, want only rule-gone", delta.Fixed)
	}
}

func TestDiffFindingsTreatsAnAbsentBaseAsAllIntroduced(t *testing.T) {
	fresh := findingstest.Finding("rule-fresh", api.FindingLevelCritical, "fresh", "a.go", 1)
	delta := diffFindings(nil, []api.SecurityFinding{fresh}, readAll())
	if len(delta.Introduced) != 1 || len(delta.Fixed) != 0 || delta.Persisted != 0 {
		t.Fatalf("delta = %+v", delta)
	}
}

func TestBaseTargetsNamesChangedAndDeletedFilesOnly(t *testing.T) {
	store := scanbase.NewSQLStore(testdbfixture.Open(t, "store.db"))
	snapshots := snapshottest.Open(t, store.DB(), t.TempDir())
	root := t.TempDir()
	for _, rel := range []string{"a.go", "pkg/b.go", "pkg/c.go", "gone.go", "other.go"} {
		writeScanSource(t, root, rel, rel)
	}
	base, err := snapshots.EnsurePath(t.Context(), root, sourcesnapshot.VerifyStat)
	testutil.FailErr(t, "publish base", err)
	targets, err := baseTargets(t.Context(), snapshots, base, []string{"a.go", "pkg"}, []string{"gone.go"})
	testutil.FailErr(t, "base targets", err)
	got := make(map[string]bool, len(targets))
	for _, entry := range targets {
		got[entry.Path] = true
	}
	for _, want := range []string{"a.go", "pkg/b.go", "pkg/c.go", "gone.go"} {
		if !got[want] {
			t.Fatalf("base targets %v miss %s", got, want)
		}
	}
	if len(got) != 4 {
		t.Fatalf("base targets = %v", got)
	}
}

func TestSingleFileRejectsSpanningFindings(t *testing.T) {
	finding := findingstest.Finding("rule", api.FindingLevelHigh, "x", "pkg/deep/file.go", 7)
	file, single := singleFile(finding)
	if !single || file != "pkg/deep/file.go" {
		t.Fatalf("singleFile = %q %v", file, single)
	}
	spanning := finding
	spanning.Locations = append(spanning.Locations, api.SecurityFindingLocation{URI: "other.go", StartLine: 1})
	if _, single := singleFile(spanning); single {
		t.Fatal("a finding across files counted as single-file")
	}
}

func TestRecordFindingHistoryDoesNotEmitOnDeltaWhenEventPersistenceFails(t *testing.T) {
	root := ledgerRoot(t)
	store := ledgerFixture(t, root, "sast", "execution-1")
	deltaCalls := 0
	runner := &Runner{
		reads:    store.Reads,
		runs:     store.Runs,
		findings: store.Findings,
		ignores:  store.Ignores,
		OnDelta: func(context.Context, api.CodeScan, DeltaAttribution) {
			deltaCalls++
		},
	}

	finding := findingstest.Finding("rule-a", api.FindingLevelHigh, "unsafe input", "a.go", 7)
	result := &scanoutput.Result{Findings: []api.SecurityFinding{finding}}
	scanoutput.NormalizeResultPaths(result, root)
	job := ledgerScan(t, store, "fail-history-write", root, "sast", api.ScanTargetFull, api.ScanCoverageComplete, result.Findings...)

	// Force RecordFindingHistory to fail at the SQLite write boundary while
	// findingHistory's read path still computes a non-empty delta.
	_, err := store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER block_finding_event_insert
		BEFORE INSERT ON scan_finding_events
		BEGIN
			SELECT RAISE(ABORT, 'simulated finding event write failure');
		END;
	`)
	testutil.FailErr(t, "create trigger", err)

	runner.recordFindingHistoryWithBase(t.Context(), &job, result, nil, nil)
	if deltaCalls != 0 {
		t.Fatalf("OnDelta called %d time(s) after RecordFindingHistory failed, want 0", deltaCalls)
	}

	// Control: once event persistence succeeds, OnDelta fires once.
	_, err = store.DB().ExecContext(t.Context(), `DROP TRIGGER block_finding_event_insert`)
	testutil.FailErr(t, "drop trigger", err)
	runner.recordFindingHistoryWithBase(t.Context(), &job, result, nil, nil)
	if deltaCalls != 1 {
		t.Fatalf("OnDelta called %d time(s) after RecordFindingHistory succeeded, want 1", deltaCalls)
	}
}

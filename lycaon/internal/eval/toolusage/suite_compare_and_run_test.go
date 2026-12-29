package toolusage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/harnessfixture"
)

func TestCompareSuitesChecksEveryRunDigestAndReportsExhaustedInTotals(t *testing.T) {
	baseline := SuiteReport{
		Version: 1, SuiteID: "s1", SuiteSHA256: "suite-hash", Label: "base", ExpectedModel: "m1",
		Cases: []CaseReport{
			{ID: "c1", Run: 1, FixtureSHA256: "digest-run1-a", Status: "passed"},
			{ID: "c1", Run: 2, FixtureSHA256: "digest-run2", Status: "interaction_exhausted"},
		},
	}
	mismatched := SuiteReport{
		Version: 1, SuiteID: "s1", SuiteSHA256: "suite-hash", Label: "cand", ExpectedModel: "m1",
		Cases: []CaseReport{
			{ID: "c1", Run: 1, FixtureSHA256: "digest-run1-b", Status: "passed"},
			{ID: "c1", Run: 2, FixtureSHA256: "digest-run2", Status: "passed"},
		},
	}
	var buf bytes.Buffer
	if err := CompareSuites(&buf, baseline, mismatched); err == nil {
		t.Fatal("CompareSuites accepted mismatched run-1 fixture digest when run-2 matched")
	}

	matching := SuiteReport{
		Version: 1, SuiteID: "s1", SuiteSHA256: "suite-hash", Label: "cand", ExpectedModel: "m1",
		Cases: []CaseReport{
			{ID: "c1", Run: 1, FixtureSHA256: "digest-run1-a", Status: "passed"},
			{ID: "c1", Run: 2, FixtureSHA256: "digest-run2", Status: "passed"},
		},
	}
	buf.Reset()
	if err := CompareSuites(&buf, baseline, matching); err != nil {
		t.Fatalf("CompareSuites matched pair: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "cases=2 passed=1 partial=0 blocked=0 failed=0 exhausted=1 errors=0 unreviewed=0") {
		t.Fatalf("CompareSuites output did not account for interaction_exhausted in groups:\n%s", out)
	}
}

func TestSuiteRunClaimExclusiveCloneAndReportSaveClassification(t *testing.T) {
	reportPath := filepath.Join(t.TempDir(), "report.json")
	if err := claimSuiteReportPath(reportPath); err != nil {
		t.Fatalf("first claimSuiteReportPath: %v", err)
	}
	if err := claimSuiteReportPath(reportPath); err == nil {
		t.Fatal("second claimSuiteReportPath succeeded; concurrent runs could overwrite one report")
	}
	if _, err := os.Stat(reportPath); err != nil {
		t.Fatalf("claimed report path missing: %v", err)
	}

	orig := SuiteCase{
		CorpusTask: CorpusTask{
			ID:        "c1",
			Prompt:    "read ${sandbox_path}",
			FollowUps: []CorpusFollowUp{{Prompt: "follow"}},
		},
		Prelude: []harnessfixture.PreludeStep{{ID: "s1"}},
	}
	cloned := cloneSuiteCase(orig)
	cloned.Prompt = "read /tmp/run1"
	cloned.Prelude[0].ID = "mutated"
	cloned.FollowUps[0].Prompt = "mutated"
	if orig.Prompt != "read ${sandbox_path}" || orig.Prelude[0].ID != "s1" || orig.FollowUps[0].Prompt != "follow" {
		t.Fatalf("cloneSuiteCase shared mutable state with original: %+v", orig)
	}

	// A harness report_save failure joined with a model failure must stay status="error", not "failed".
	joined := errors.Join(
		&ExecutionFailure{Kind: "model", Code: "interaction_exhausted"},
		&ExecutionFailure{Kind: "harness", Code: "report_save"},
	)
	got := failedSuiteCase(CaseReport{ID: "c1"}, joined, true)
	if got.Status != "error" {
		t.Fatalf("status = %q, want %q for joined report_save harness failure", got.Status, "error")
	}
}

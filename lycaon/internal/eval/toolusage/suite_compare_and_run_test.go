package toolusage

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestInstallPreludeTwoRunsDistinctSandboxPaths(t *testing.T) {
	var sentPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Prelude harnessfixture.Prelude `json:"prelude"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode preparation payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(payload.Prelude.Steps) != 1 {
			t.Errorf("steps len = %d, want 1", len(payload.Prelude.Steps))
		} else if p, ok := payload.Prelude.Steps[0].Args["path"].(string); ok {
			sentPaths = append(sentPaths, p)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	client := newLiveClient(srv.URL, "test-token")
	baseSpec := SuiteCase{
		CorpusTask: CorpusTask{ID: "c1"},
		Prelude: []harnessfixture.PreludeStep{{
			ID:   "prep",
			Tool: "write_file",
			Args: map[string]any{"path": "${sandbox_path}/target.txt"},
			JSON: map[string]any{"expected": "${sandbox_path}"},
		}},
		SandboxStep: "prep",
	}

	run1Spec := cloneSuiteCase(baseSpec)
	run1Report := CaseReport{
		SessionID: "sess-1",
		Sandbox:   &SandboxEvidence{Path: "/tmp/sandbox-run-1", Port: 41001},
	}
	if err := client.installPrelude(t.Context(), &run1Spec, &run1Report); err != nil {
		t.Fatalf("run 1 installPrelude: %v", err)
	}

	run2Spec := cloneSuiteCase(baseSpec)
	run2Report := CaseReport{
		SessionID: "sess-2",
		Sandbox:   &SandboxEvidence{Path: "/tmp/sandbox-run-2", Port: 41002},
	}
	if err := client.installPrelude(t.Context(), &run2Spec, &run2Report); err != nil {
		t.Fatalf("run 2 installPrelude: %v", err)
	}

	if len(sentPaths) != 2 || sentPaths[0] != "/tmp/sandbox-run-1/target.txt" || sentPaths[1] != "/tmp/sandbox-run-2/target.txt" {
		t.Fatalf("sent sandbox paths = %v, want [/tmp/sandbox-run-1/target.txt /tmp/sandbox-run-2/target.txt]", sentPaths)
	}
	if baseSpec.Prelude[0].Args["path"] != "${sandbox_path}/target.txt" {
		t.Fatalf("baseSpec Prelude Args mutated in place: %v", baseSpec.Prelude[0].Args)
	}
}

func TestCollectSuiteResultPrefersJoinedHarnessFaultOverExhaustedAndBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client := newLiveClient(srv.URL, "test-token")
	opts := SuiteOptions{CaptureDir: t.TempDir()}
	spec := SuiteCase{CorpusTask: CorpusTask{ID: "c1"}}

	cases := []struct {
		name   string
		runErr error
	}{
		{
			name: "exhausted joined with harness fault",
			runErr: errors.Join(
				interactionExhausted{},
				&ExecutionFailure{Kind: "harness", Code: "bench_fault"},
			),
		},
		{
			name: "blocked joined with harness fault",
			runErr: errors.Join(
				humanInputRequired{},
				&ExecutionFailure{Kind: "harness", Code: "bench_fault"},
			),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collectSuiteResult(t.Context(), client, opts, spec, CaseReport{ID: "c1", SessionID: "s1"}, tc.runErr, nil)
			if got.Status != "error" {
				t.Fatalf("status = %q, want %q when harness fault is joined", got.Status, "error")
			}
			if got.Failure == nil || got.Failure.Kind != "harness" {
				t.Fatalf("failure = %+v, want harness failure", got.Failure)
			}
		})
	}
}

func TestCompareSuitesRefusesUnfinishedCases(t *testing.T) {
	for _, unfinished := range []string{"interrupted", "running", ""} {
		t.Run("status_"+unfinished, func(t *testing.T) {
			baseline := SuiteReport{
				Version: 1, SuiteID: "s1", SuiteSHA256: "suite-hash", Label: "base", ExpectedModel: "m1",
				Cases: []CaseReport{
					{ID: "c1", Run: 1, FixtureSHA256: "digest-1", Status: unfinished},
				},
			}
			candidate := SuiteReport{
				Version: 1, SuiteID: "s1", SuiteSHA256: "suite-hash", Label: "cand", ExpectedModel: "m1",
				Cases: []CaseReport{
					{ID: "c1", Run: 1, FixtureSHA256: "digest-1", Status: "passed"},
				},
			}
			var buf bytes.Buffer
			if err := CompareSuites(&buf, baseline, candidate); err == nil {
				t.Fatalf("CompareSuites accepted unfinished case status %q:\n%s", unfinished, buf.String())
			}
		})
	}
}

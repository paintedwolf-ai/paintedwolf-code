package workercompletion_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFormatWorkerCompletionEnvelope(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          "job-1",
		ChildSessionID: "child-1",
		AgentType:      "implementer",
		State:          "partial",
		HintCode:       "WORKER_SUMMARY_NO_ARTIFACT",
		Body:           "no disk proof",
	})
	if strings.Contains(out, "job-1") || strings.Contains(out, "child-1") {
		t.Fatalf("out = %q names host identity", out)
	}
	if !strings.Contains(out, `state="partial"`) {
		t.Fatalf("out = %q", out)
	}
	if !strings.Contains(out, "<task_result>") || !strings.Contains(out, "no disk proof") {
		t.Fatalf("out = %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeIncludesMergeStatus(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:       "job-2",
		State:       "complete",
		MergeStatus: "pending",
	})
	if !strings.Contains(out, `merge_status="pending"`) {
		t.Fatalf("out = %q", out)
	}
	if strings.Contains(out, "workspace_root") {
		t.Fatalf("completion XML must not name a workspace_root: %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeScrubsWorkerBranchPaths(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-3",
		State: "complete",
		Body:  "built at /Users/me/.config/paintedwolf-dev/worker-branches/5d960b8f0a1ff696/582d661b-6b3c-4018-a646-0e1468aeb7e6/src/main.rs",
	})
	if strings.Contains(out, "worker-branches") || strings.Contains(out, "paintedwolf") {
		t.Fatalf("completion XML leaked a worker-branch path: %q", out)
	}
	if !strings.Contains(out, "src/main.rs") {
		t.Fatalf("scrubbed body should keep the repo-relative suffix: %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeOpenState(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:       "job-3",
		State:       "open",
		MergeStatus: "pending",
		AgentType:   "implementer",
	})
	if !strings.Contains(out, `state="open"`) {
		t.Fatalf("out = %q", out)
	}
	if !strings.Contains(out, "changes open on branch") {
		t.Fatalf("out = %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeStateSummaries(t *testing.T) {
	for state, want := range map[string]string{
		"partial": "finished with remaining work",
		"held":    "is held",
		"failed":  "failed",
	} {
		out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
			JobID: "job-3", ChildSessionID: "child-3", AgentType: "implementer", State: state,
		})
		if !strings.Contains(out, want) {
			t.Fatalf("state %q out = %q", state, out)
		}
	}
}

func TestFormatWorkerCompletionEnvelopeRejectsInvalidState(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-3", ChildSessionID: "child-3", AgentType: "implementer", State: "completed",
	})
	if out != "" {
		t.Fatalf("out = %q want empty", out)
	}
}

func TestFormatWorkerCompletionEnvelopeOmitsReceiptLedger(t *testing.T) {
	declaredCommand := "check"
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:   "job-receipts",
		State:   "complete",
		Summary: "surveyed auth",
		Proof: workercompletion.WorkerCompletionProof{
			ChangedPaths: []string{"internal/auth/token.go"},
			Changed:      &api.ChangedPathSummary{Files: 1, Sample: []string{"internal/auth/token.go"}},
			ReceiptCount: 86,
			InvocationReceipts: []workercompletion.WorkerInvocationReceipt{{
				ID:               "6bef141c-dd8d-480c-b428-edb5338297fd",
				Tool:             "grep",
				Status:           api.InvocationStatusCompleted,
				SourceRevision:   "223bb346-4a7d-4325-8023-7855fffc2f54:240",
				SourceRootDigest: "f7945ae9afbd0dfcd5469ff89715fb0e",
			}},
			SourceRevision:   "223bb346-4a7d-4325-8023-7855fffc2f54:240",
			SourceRootDigest: "f7945ae9afbd0dfcd5469ff89715fb0e",
			DeclaredCommand:  &declaredCommand,
		},
		Report: workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "surveyed auth"},
	})
	for _, banned := range []string{
		"invocation_receipts", "6bef141c", "source_revision", "source_root_digest",
		"declared_command", "<digest>", "<task_result>",
	} {
		if strings.Contains(out, banned) {
			t.Fatalf("parent envelope leaked %q: %s", banned, out)
		}
	}
	if !strings.Contains(out, "receipt_count") || !strings.Contains(out, "internal/auth/token.go") {
		t.Fatalf("proof_json missing: %s", out)
	}
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(out)
	if !ok {
		t.Fatal("expected parse ok")
	}
	if len(env.Proof.InvocationReceipts) != 0 || env.Proof.SourceRevision != "" {
		t.Fatalf("parsed receipts/revision: %+v", env.Proof)
	}
	if env.Proof.ReceiptCount != 86 || env.Body != "" || env.Digest != "" {
		t.Fatalf("parsed envelope = %+v", env)
	}
}

func TestFormatWorkerCompletionEnvelopeOmitsTaskResultWhenReportPresent(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:   "job-report",
		State:   "complete",
		Summary: "surveyed auth",
		Body:    "surveyed auth in a longer essay that nearly duplicates the summary",
		Report:  workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "surveyed auth"},
	})
	if strings.Contains(out, "<task_result>") {
		t.Fatalf("report_json already carries the survey: %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeKeepsDistinctTaskResult(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:    "job-hint",
		State:    "partial",
		HintCode: "WORKER_SUMMARY_NO_ARTIFACT",
		Summary:  "implementer finished",
		Body:     "no disk proof",
	})
	if !strings.Contains(out, "<task_result>") || !strings.Contains(out, "no disk proof") {
		t.Fatalf("distinct body should stay: %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeOmitsDigestWhenDecisionPresent(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:   "job-dec",
		State:   "needs_decision",
		Summary: "implementer needs a decision: chown cache?",
		Body:    "NEEDS DECISION — chown cache?",
		Digest:  "Host worker digest",
		DecisionRequest: &api.WorkerDecisionRequest{
			WorkerID: "job-dec", Question: "chown cache?", Options: []string{"yes", "no"},
		},
	})
	if strings.Contains(out, "<digest>") {
		t.Fatalf("unexpected <digest>: %q", out)
	}
	if !strings.Contains(out, "<decision_request_json>") {
		t.Fatalf("missing decision_request_json: %q", out)
	}
}

func TestFormatWorkerCompletionEnvelopeKeepsDigestWithoutReport(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:   "job-digest",
		State:   "complete",
		Summary: "done",
		Digest:  "Host worker digest — agent=scout status=complete",
	})
	if !strings.Contains(out, "<digest>Host worker digest") {
		t.Fatalf("digest should stay when report_json is absent: %q", out)
	}
	if strings.Contains(out, "<task_result>") {
		t.Fatalf("empty distinct body should omit task_result: %q", out)
	}
}

func TestParseWorkerCompletionEnvelopeReportJSON(t *testing.T) {
	content := `<task job_id="j-impl" agent_type="implementer" state="complete">
  <report_json>{"leg_status":"complete","brief":"done"}</report_json>
</task>`
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(content)
	if !ok {
		t.Fatal("expected parse ok")
	}
	if env.AgentType != "implementer" {
		t.Fatalf("agent_type = %q", env.AgentType)
	}
	if env.Report.LegStatus != "complete" || env.Report.Brief != "done" {
		t.Fatalf("report = %+v", env.Report)
	}
}

func TestFormatWorkerCompletionEnvelopeFormatsJSONAcrossMultipleLines(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          "job-multiline",
		ChildSessionID: "child-multiline",
		AgentType:      "repo-researcher",
		State:          "needs_decision",
		Summary:        "mapped handlers",
		Proof: workercompletion.WorkerCompletionProof{
			ChangedPaths: []string{"internal/a.go", "internal/b.go"},
			ReceiptCount: 4,
		},
		Report: workercompletion.WorkerCompletionReport{
			LegStatus:     "partial",
			Brief:         "mapped two handlers",
			ObjectivesMet: []string{"first objective", "second objective"},
			Findings: []workercompletion.WorkerFinding{
				{Path: "internal/a.go", Line: 10, Note: "first finding"},
				{Path: "internal/b.go", Line: 20, Note: "second finding"},
			},
		},
		DecisionRequest: &api.WorkerDecisionRequest{
			WorkerID: "job-multiline",
			Question: "include generated files?",
			Options:  []string{"yes", "no"},
		},
	})
	lines := strings.Split(out, "\n")
	if len(lines) < 20 {
		t.Fatalf("expected multi-line envelope for line-based paging, got %d lines:\n%s", len(lines), out)
	}
	firstLine, secondLine := -1, -1
	for i, line := range lines {
		if strings.Contains(line, "internal/a.go") && strings.Contains(line, "path") {
			firstLine = i
		}
		if strings.Contains(line, "internal/b.go") && strings.Contains(line, "path") {
			secondLine = i
		}
	}
	if firstLine < 0 || secondLine < 0 || firstLine == secondLine {
		t.Fatalf("findings must span separate lines (first=%d second=%d):\n%s", firstLine, secondLine, out)
	}
	parsed, ok := workercompletion.ParseWorkerCompletionEnvelope(out)
	if !ok {
		t.Fatalf("expected multi-line envelope to round-trip:\n%s", out)
	}
	if len(parsed.Report.Findings) != 2 || parsed.DecisionRequest == nil || parsed.Proof.ReceiptCount != 4 {
		t.Fatalf("round-trip parsed = %+v", parsed)
	}
}

func TestParseWorkerCompletionEnvelopeLegacyChangedPathsAndModernPrecedence(t *testing.T) {
	t.Parallel()

	// Real XML-escaped legacy v1.0.2 envelope with only changed_paths in proof_json.
	legacyXML := `<task agent_type="implementer" state="complete">
  <summary>legacy worker</summary>
  <proof_json>{
  &#34;changed_paths&#34;: [
    &#34;pkg/a.go&#34;,
    &#34;pkg/b.go&#34;
  ],
  &#34;workspace_dirty&#34;: true
}</proof_json>
</task>`
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(legacyXML)
	if !ok {
		t.Fatal("expected legacy XML envelope to parse")
	}
	summary := env.Proof.EffectiveChangedSummary()
	if summary == nil || summary.Files != 2 || len(summary.Sample) != 2 {
		t.Fatalf("legacy envelope summary = %+v, want files=2", summary)
	}

	// Explicit modern changed summary must take precedence over legacy changed_paths.
	mixedXML := `<task agent_type="implementer" state="complete">
  <summary>mixed worker</summary>
  <proof_json>{
  &#34;changed&#34;: {
    &#34;files&#34;: 1,
    &#34;sample&#34;: [&#34;modern/kept.go&#34;]
  },
  &#34;changed_paths&#34;: [&#34;legacy/ignored1.go&#34;, &#34;legacy/ignored2.go&#34;]
}</proof_json>
</task>`
	mixedEnv, ok := workercompletion.ParseWorkerCompletionEnvelope(mixedXML)
	if !ok {
		t.Fatal("expected mixed XML envelope to parse")
	}
	mixedSummary := mixedEnv.Proof.EffectiveChangedSummary()
	if mixedSummary == nil || mixedSummary.Files != 1 || len(mixedSummary.Sample) != 1 || mixedSummary.Sample[0] != "modern/kept.go" {
		t.Fatalf("mixed envelope summary = %+v, want explicit modern summary preserved", mixedSummary)
	}
}

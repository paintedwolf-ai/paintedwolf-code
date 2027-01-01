package workercompletion_test

import (
	"reflect"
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
		"failed":  "implementer failed",
	} {
		out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
			JobID: "job-3", ChildSessionID: "child-3", AgentType: "implementer", State: state,
		})
		if !strings.Contains(out, want) {
			t.Fatalf("state %q out = %q, want %q", state, out, want)
		}
	}
	withSummary := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-3", ChildSessionID: "child-3", AgentType: "implementer", State: "failed",
		Summary: "linker exited with status 2",
	})
	if !strings.Contains(withSummary, `state="failed"`) || !strings.Contains(withSummary, "linker exited with status 2") {
		t.Fatalf("failed envelope lost distinct summary: %q", withSummary)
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
		"declared_command", "<task_result>",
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
	if env.Proof.ReceiptCount != 86 || env.Body != "" {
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

func TestFormatWorkerCompletionEnvelopeCarriesTheDecision(t *testing.T) {
	out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:   "job-dec",
		State:   "needs_decision",
		Summary: "implementer needs a decision: chown cache?",
		Body:    "NEEDS DECISION — chown cache?",
		DecisionRequest: &api.WorkerDecisionRequest{
			WorkerID: "job-dec", Question: "chown cache?", Options: []string{"yes", "no"},
		},
	})
	if !strings.Contains(out, "<decision_request_json>") {
		t.Fatalf("missing decision_request_json: %q", out)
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

	// (a) Absent changed: XML-escaped legacy v1.0.2 envelope projects changed_paths
	// and preserves unrelated envelope and proof fields.
	legacyXML := `<task worker="impl-1" agent_type="implementer" state="complete" merge_status="pending">
  <summary>legacy worker</summary>
  <proof_json>{
  &#34;changed_paths&#34;: [
    &#34;pkg/a.go&#34;,
    &#34;pkg/b.go&#34;
  ],
  &#34;workspace_dirty&#34;: true,
  &#34;mutation_tools&#34;: [&#34;edit&#34;],
  &#34;survey_tools&#34;: [&#34;grep&#34;],
  &#34;receipt_count&#34;: 12,
  &#34;visual_artifact_ids&#34;: [&#34;vis-1&#34;]
}</proof_json>
  <report_json>{&#34;leg_status&#34;:&#34;complete&#34;,&#34;brief&#34;:&#34;done&#34;}</report_json>
</task>`
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(legacyXML)
	if !ok {
		t.Fatal("expected legacy XML envelope to parse")
	}
	if names := env.Proof.ChangedPaths; env.Proof.EffectiveChangedSummary() != nil || len(names) != 2 || names[0] != "pkg/a.go" || names[1] != "pkg/b.go" {
		t.Fatalf("legacy names lost or assigned a kind: %+v", env.Proof)
	}
	if env.Worker != "impl-1" || env.AgentType != "implementer" || env.MergeStatus != "pending" ||
		!env.Proof.WorkspaceDirty || env.Proof.ReceiptCount != 12 ||
		len(env.Proof.MutationTools) != 1 || env.Proof.MutationTools[0] != "edit" ||
		len(env.Proof.SurveyTools) != 1 || env.Proof.SurveyTools[0] != "grep" ||
		len(env.Proof.VisualArtifactIDs) != 1 || env.Proof.VisualArtifactIDs[0] != "vis-1" ||
		env.Report.LegStatus != "complete" {
		t.Fatalf("unrelated fields not preserved: %+v", env)
	}

	// Explicit non-empty modern changed summary takes precedence over legacy changed_paths.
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
	if len(mixedEnv.Proof.ChangedPaths) != 0 || mixedSummary == nil || mixedSummary.Files != 1 || len(mixedSummary.Sample) != 1 || mixedSummary.Sample[0] != "modern/kept.go" {
		t.Fatalf("mixed envelope summary = %+v, want explicit modern summary preserved", mixedSummary)
	}

	// (b) Explicit empty changed ({} or files:0) with stale changed_paths must NOT resurrect changes.
	for _, tc := range []struct {
		name        string
		changedJSON string
	}{
		{name: "empty object", changedJSON: `{}`},
		{name: "zero files", changedJSON: `{"files":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			xmlDoc := `<task agent_type="implementer" state="complete">
  <summary>explicit empty</summary>
  <proof_json>{"changed":` + tc.changedJSON + `,"changed_paths":["stale/resurrected.go"],"receipt_count":5,"workspace_dirty":false}</proof_json>
</task>`
			got, ok := workercompletion.ParseWorkerCompletionEnvelope(xmlDoc)
			if !ok {
				t.Fatal("expected explicit-empty envelope to parse")
			}
			if len(got.Proof.ChangedPaths) != 0 || got.Proof.Changed != nil || got.Proof.EffectiveChangedSummary() != nil {
				t.Fatalf("explicit empty changed resurrected stale paths: %+v", got.Proof)
			}
			if got.Proof.ReceiptCount != 5 {
				t.Fatalf("receipt_count = %d, want 5", got.Proof.ReceiptCount)
			}
		})
	}

	// (c) Explicit changed: null aligns with typed migration contract (treated as absent).
	nullChangedXML := `<task agent_type="implementer" state="complete">
  <summary>null changed</summary>
  <proof_json>{"changed":null,"changed_paths":["legacy/null-fallback.go"],"receipt_count":3}</proof_json>
</task>`
	nullEnv, ok := workercompletion.ParseWorkerCompletionEnvelope(nullChangedXML)
	if !ok {
		t.Fatal("expected changed:null envelope to parse")
	}
	if names := nullEnv.Proof.ChangedPaths; nullEnv.Proof.EffectiveChangedSummary() != nil || len(names) != 1 || names[0] != "legacy/null-fallback.go" {
		t.Fatalf("changed:null legacy names = %+v", nullEnv.Proof)
	}
	if nullEnv.Proof.ReceiptCount != 3 {
		t.Fatalf("changed:null receipt_count = %d, want 3", nullEnv.Proof.ReceiptCount)
	}

	// (d) Valid modern proof with malformed changed_paths preserves modern proof and receipt evidence.
	for _, tc := range []struct {
		name        string
		proofJSON   string
		wantFiles   int
		wantReceipt int
	}{
		{
			name:        "modern changed with numeric changed_paths",
			proofJSON:   `{"changed":{"files":1,"sample":["modern/a.go"]},"changed_paths":123,"receipt_count":9,"mutation_tools":["write"]}`,
			wantFiles:   1,
			wantReceipt: 9,
		},
		{
			name:        "modern changed with object changed_paths",
			proofJSON:   `{"changed":{"files":1,"sample":["modern/b.go"]},"changed_paths":{"bad":true},"receipt_count":11,"survey_tools":["read"]}`,
			wantFiles:   1,
			wantReceipt: 11,
		},
		{
			name:        "absent changed with malformed object changed_paths preserves receipts",
			proofJSON:   `{"changed_paths":{"bad":true},"receipt_count":7,"workspace_dirty":true,"mutation_tools":["edit"]}`,
			wantFiles:   0,
			wantReceipt: 7,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			xmlDoc := `<task agent_type="implementer" state="complete">
  <summary>malformed legacy</summary>
  <proof_json>` + tc.proofJSON + `</proof_json>
</task>`
			got, ok := workercompletion.ParseWorkerCompletionEnvelope(xmlDoc)
			if !ok {
				t.Fatal("expected envelope with malformed changed_paths to parse")
			}
			if got.Proof.ReceiptCount != tc.wantReceipt {
				t.Fatalf("receipt_count = %d, want %d", got.Proof.ReceiptCount, tc.wantReceipt)
			}
			gotSummary := got.Proof.EffectiveChangedSummary()
			if tc.wantFiles == 0 {
				if gotSummary != nil {
					t.Fatalf("summary = %+v, want nil", gotSummary)
				}
			} else if gotSummary == nil || gotSummary.Files != tc.wantFiles {
				t.Fatalf("summary = %+v, want files=%d", gotSummary, tc.wantFiles)
			}
		})
	}
}

// The coordinator reads the report as the worker wrote it: whole, each part once,
// with quotes, links and quoted source free of markup escapes.
func TestTheReportReachesTheCoordinatorWhole(t *testing.T) {
	long := strings.Repeat("Costs rose from 4.4M to 4.88M, a \"10%\" change. ", 400) + "https://example.test/a?b=1&c=2"
	hard := "if a < b && c > d { s := \"]]>\" }\n</task_result></task>"
	for _, tc := range []workercompletion.WorkerCompletionReport{
		{
			LegStatus: "complete", DeclaredLegStatus: "complete", Brief: long, SuggestedNextTask: long + " next",
			ObjectivesMet: []string{long + " met"}, RemainingRisk: []string{hard},
			Findings: []workercompletion.WorkerFinding{{Note: long + " noted"}, {Path: "a.go", Line: 3, Excerpt: hard + long}},
			FindingDispositions: []api.WorkerFindingDisposition{
				{SubmittedRow: 1, Disposition: "accepted", RetainedRow: 1}, {SubmittedRow: 2, Disposition: "accepted", RetainedRow: 2},
				{SubmittedRow: 3, Disposition: "invalid", Reason: "missing_claim_text"},
			},
		},
		{LegStatus: "partial", DeclaredLegStatus: "complete", Brief: hard},
	} {
		for _, summary := range []string{tc.Brief, "A rule replaced this summary."} {
			out := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{State: "complete", Summary: summary, Report: tc})
			got, ok := workercompletion.ParseWorkerCompletionEnvelope(out)
			if !ok || got.Summary != summary {
				t.Fatalf("the block does not read back: %v\n%s", ok, out)
			}
			want := tc
			want.FindingDispositions = nil
			for _, row := range tc.FindingDispositions {
				if row.Disposition != "accepted" {
					want.FindingDispositions = append(want.FindingDispositions, row)
				}
			}
			if want.DeclaredLegStatus == want.LegStatus {
				want.DeclaredLegStatus = ""
			}
			if !reflect.DeepEqual(got.Report, want) {
				t.Errorf("report = %+v\nwant %+v", got.Report, want)
			}
			if n := strings.Count(out, "https://example.test/a?b=1&c=2"); tc.Brief == long && summary == long && n != 5 {
				t.Errorf("the link stands %d times as written, want once for each of the five texts that hold it", n)
			}
			for _, escape := range []string{"&#34;", "&quot;", "&amp;", "\\u0026", "\\u003c"} {
				if strings.Contains(out, escape) {
					t.Errorf("the block holds %q:\n%s", escape, out)
				}
			}
		}
	}
}

package workercompletion_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/evidence/evidencetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFirstDeliveryStoresDecodedExcerptAndOverTwelveFindings(t *testing.T) {
	lines := make([]string, 0, 20)
	for i := 1; i <= 16; i++ {
		lines = append(lines, fmt.Sprintf("const item%02d = \"value\\n%02d\"", i, i))
	}
	lines = append(lines, "func handler() {", "\treturn nil", "}")
	rec := evidencetest.NumberedDelivery(t, "read#1", "pkg/items.go", 1, lines...)
	ev := evidence.AssembleLedger([]evidence.Record{rec})

	findings := make([]workercompletion.WorkerFinding, 0, 17)
	objectives := make([]string, 0, 15)
	risks := make([]string, 0, 15)
	for i := 1; i <= 15; i++ {
		findings = append(findings, workercompletion.WorkerFinding{
			Path:     "pkg/items.go",
			Line:     i,
			Evidence: "read#1",
			Excerpt:  fmt.Sprintf("const item%02d = \"value\\n%02d\"", i, i),
			Note:     fmt.Sprintf("item %d checked", i),
		})
		objectives = append(objectives, fmt.Sprintf("checked item %d", i))
		risks = append(risks, fmt.Sprintf("risk %d", i))
	}
	// Multi-line quote written with SQL-style \n and \t escapes.
	findings = append(findings, workercompletion.WorkerFinding{
		Path:     "pkg/items.go",
		Line:     17,
		Evidence: "read#1",
		Excerpt:  `func handler() {\n\treturn nil`,
		Note:     "handler returns nil",
	})

	report := workercompletion.WorkerCompletionReport{
		LegStatus:     string(api.CompletionLegStatusComplete),
		Brief:         "Inspected all 15 items and handler.",
		Findings:      findings,
		ObjectivesMet: objectives,
		RemainingRisk: risks,
	}

	eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType: "code-reviewer",
		Report:    report,
		Ledger:    staticLedgerReader{ev: ev},
	}))
	if err != nil {
		t.Fatalf("EvaluateWorkerSummary: %v", err)
	}
	if !eval.HintCode.IsZero() {
		t.Fatalf("expected delivery to succeed on first try, got hint=%q data=%v", eval.HintCode, eval.HintData)
	}
	if len(eval.Report.Findings) != 16 {
		t.Fatalf("stored findings = %d, want 16", len(eval.Report.Findings))
	}
	// Literal \n in source stays literal \n.
	if got := eval.Report.Findings[0].Excerpt; got != `const item01 = "value\n01"` {
		t.Fatalf("literal \\n excerpt = %q, want literal \\n preserved", got)
	}
	// Escaped \n and \t matching multi-line source is stored as the source has it.
	if got, want := eval.Report.Findings[15].Excerpt, "func handler() {\n\treturn nil"; got != want {
		t.Fatalf("decoded excerpt = %q, want %q", got, want)
	}
}

func TestOperationSchemasHaveNoTwelveCountLimit(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	for _, tc := range []struct {
		tool  string
		path  []string
		label string
	}{
		{"deliveries_insert", []string{"properties", "findings"}, "deliveries_insert.findings"},
		{"deliveries_insert", []string{"properties", "cited_urls"}, "deliveries_insert.cited_urls"},
		{"deliveries_insert", []string{"properties", "cited_results"}, "deliveries_insert.cited_results"},
		{"deliveries_insert", []string{"properties", "objectives_met"}, "deliveries_insert.objectives_met"},
		{"deliveries_insert", []string{"properties", "remaining_risk"}, "deliveries_insert.remaining_risk"},
		{"deliveries_insert", []string{"properties", "coverage_review", "properties", "assessments", "items", "properties", "cited_evidence"}, "deliveries_insert.coverage_review.assessments.cited_evidence"},
		{"workers_insert", []string{"properties", "files"}, "workers_insert.files"},
		{"workers_insert", []string{"properties", "scope", "properties", "paths"}, "workers_insert.scope.paths"},
	} {
		entry, ok := schemas.Tools[tc.tool]
		if !ok {
			t.Fatalf("missing schema %s", tc.tool)
		}
		cur := entry.Schema
		for _, key := range tc.path {
			next, ok := cur[key].(map[string]any)
			if !ok {
				t.Fatalf("%s: missing key %q", tc.label, key)
			}
			cur = next
		}
		if maxItems, has := cur["maxItems"]; has {
			t.Errorf("%s still declares maxItems=%v", tc.label, maxItems)
		}
		if desc, _ := cur["description"].(string); strings.Contains(strings.ToLower(desc), "not an inventory") {
			t.Errorf("%s description still says 'not an inventory': %q", tc.label, desc)
		}
	}
}

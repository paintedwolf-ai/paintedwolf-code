package workercompletion_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/evidence/evidencetest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

type firstDeliveryLedger struct{ ev evidence.Ledger }

func (l firstDeliveryLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return l.ev, nil
}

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
		AgentType:      "code-reviewer",
		ChildSessionID: "child-first-delivery",
		Report:         report,
		Ledger:         firstDeliveryLedger{ev: ev},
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

func TestWritingWorkerRoundChangesEnvelopeMatrix(t *testing.T) {
	for _, round := range []int{1, 2} {
		for _, tc := range []struct {
			name             string
			proof            workercompletion.WorkerCompletionProof
			wantContains     string
			wantRoundChanges string
		}{
			{
				name: "with_changes",
				proof: workercompletion.WorkerCompletionProof{
					Changed:        &api.ChangedPathSummary{Files: 1, Groups: []api.ChangedPathGroup{{Segment: "pkg", Files: 1, InScope: 1}}},
					WorkspaceDirty: true,
				},
				wantContains:     `"segment": "pkg"`,
				wantRoundChanges: "",
			},
			{
				name: "without_changes",
				proof: workercompletion.WorkerCompletionProof{
					RoundChanges: workercompletion.RoundChangesNone,
					ReceiptCount: 2,
				},
				wantContains:     workercompletion.RoundChangesNone,
				wantRoundChanges: workercompletion.RoundChangesNone,
			},
			{
				name: "observation_failed",
				proof: workercompletion.WorkerCompletionProof{
					WorkspaceDirty: true,
					RoundChanges:   workercompletion.RoundChangesUnknown,
					ReceiptCount:   2,
				},
				wantContains:     workercompletion.RoundChangesUnknown,
				wantRoundChanges: workercompletion.RoundChangesUnknown,
			},
		} {
			t.Run(fmt.Sprintf("round_%d/%s", round, tc.name), func(t *testing.T) {
				env := workercompletion.WorkerCompletionEnvelope{
					Worker:    "impl-1",
					AgentType: "implementer",
					State:     string(api.WorkerSummaryStatusComplete),
					Summary:   "Checked target and delivered answer.",
					NextRound: round + 1,
					Proof:     tc.proof,
					Report: workercompletion.WorkerCompletionReport{
						LegStatus: string(api.CompletionLegStatusComplete),
						Brief:     "Checked target and delivered answer.",
					},
				}
				xmlOut := workercompletion.FormatWorkerCompletionEnvelope(env)
				if !strings.Contains(xmlOut, tc.wantContains) {
					t.Fatalf("envelope XML missing %q:\n%s", tc.wantContains, xmlOut)
				}
				parsed, ok := workercompletion.ParseWorkerCompletionEnvelope(xmlOut)
				if !ok {
					t.Fatalf("ParseWorkerCompletionEnvelope failed:\n%s", xmlOut)
				}
				if parsed.Proof.RoundChanges != tc.wantRoundChanges {
					t.Fatalf("parsed RoundChanges = %q, want %q", parsed.Proof.RoundChanges, tc.wantRoundChanges)
				}
				parts := workercompletion.FormatWorkerModelParts(env, workercompletion.ReportSpill{}, time.Now())
				if len(parts) == 0 || !strings.Contains(parts[0].Content, tc.wantContains) {
					t.Fatalf("host model part missing %q: %+v", tc.wantContains, parts)
				}
			})
		}
	}
}

func TestRosterHasFileReaderMatrix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		roster []string
		want   bool
	}{
		{"implementer and code-reviewer", []string{"implementer", "code-reviewer"}, true},
		{"implementer and path-explorer", []string{"implementer", "path-explorer"}, true},
		{"implementer and web-researcher only", []string{"implementer", "web-researcher"}, false},
		{"implementer only", []string{"implementer"}, false},
		{"empty roster", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := prompts.RosterHasFileReader(tc.roster); got != tc.want {
				t.Fatalf("RosterHasFileReader(%v) = %v, want %v", tc.roster, got, tc.want)
			}
		})
	}
}

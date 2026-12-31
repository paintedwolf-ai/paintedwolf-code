package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

type citationGroundingParityGolden struct {
	HadTraceableWork bool                  `json:"had_traceable_work"`
	Grounding        api.CitationGrounding `json:"grounding"`
}

func TestWorkerSynthesisGroundingParity_crossLanguageGoldens(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	fixtureDir := filepath.Join(root, "lycaon", "test", "fixtures", "citation-grounding-parity")
	cases := map[string]citationGroundingParityGolden{
		"none.json":     buildParityGoldenNone(),
		"grounded.json": buildParityGoldenGrounded(t),
		"evidence_optional.json": {
			Grounding: *guidance.EvidenceOptionalGrounding(guidance.CoordinatorCompletionReport{}),
		},
	}
	if os.Getenv("UPDATE_CITATION_GROUNDING_PARITY_GOLDENS") == "1" {
		if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
			contractcheck.FailErr(t, "create directory", err)
		}
		for name, want := range cases {
			body, err := json.MarshalIndent(want, "", "  ")
			contractcheck.FailErr(t, "marshal "+name, err)
			path := filepath.Join(fixtureDir, name)
			if err := os.WriteFile(path, append(body, '\n'), 0o644); err != nil {
				contractcheck.FailErr(t, "write file", err)
			}
		}
		t.Skip("updated citation-grounding-parity goldens")
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(fixtureDir, name)
			body, err := os.ReadFile(path)
			testutil.FailErr(t, "read golden "+name, err)
			var got citationGroundingParityGolden
			testutil.FailErr(t, "unmarshal golden "+name, json.Unmarshal(body, &got))
			if got.HadTraceableWork != want.HadTraceableWork {
				t.Fatalf("had_traceable_work = %v want %v", got.HadTraceableWork, want.HadTraceableWork)
			}
			if !citationGroundingEqual(got.Grounding, want.Grounding) {
				t.Fatalf("grounding mismatch:\ngot  %+v\nwant %+v", got.Grounding, want.Grounding)
			}
		})
	}
}

func TestWorkerSynthesisGroundingParity_comparatorDetectsRenderedFieldDrift(t *testing.T) {
	t.Parallel()
	base := buildParityGoldenGrounded(t).Grounding
	mutations := []struct {
		name   string
		mutate func(*api.CitationGrounding)
	}{
		{"evidence_optional", func(g *api.CitationGrounding) { g.EvidenceOptional = !g.EvidenceOptional }},
		{"traced", func(g *api.CitationGrounding) { g.Traced = !g.Traced }},
		{"host_assembled", func(g *api.CitationGrounding) { g.HostAssembled = !g.HostAssembled }},
		{"hint_code", func(g *api.CitationGrounding) { g.HintCode = "grounding_hint" }},
		{"retry_count", func(g *api.CitationGrounding) { g.RetryCount++ }},
		{"observed_path_count", func(g *api.CitationGrounding) { g.ObservedPathCount++ }},
		{"prose_leak_count", func(g *api.CitationGrounding) { g.ProseLeakCount++ }},
		{"prose_advisory_count", func(g *api.CitationGrounding) { g.ProseAdvisoryCount++ }},
		{"check_label", func(g *api.CitationGrounding) { g.Checks[0].Label = "Changed" }},
		{"check_kind", func(g *api.CitationGrounding) { g.Checks[0].Kind = "changed" }},
		{"check_summary", func(g *api.CitationGrounding) { g.Checks[0].Summary = "Changed" }},
		{"check_matched", func(g *api.CitationGrounding) { g.Checks[0].Matched = []string{"other"} }},
		{"cited_evidence", func(g *api.CitationGrounding) { g.CitedEvidence[0].Verdict = "unmatched" }},
		{"evidence_records", func(g *api.CitationGrounding) { g.EvidenceRecords[0].Excerpt = "changed" }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body, err := json.Marshal(base)
			testutil.FailErr(t, "marshal base", err)
			var copyG api.CitationGrounding
			testutil.FailErr(t, "unmarshal copy", json.Unmarshal(body, &copyG))
			tc.mutate(&copyG)
			if citationGroundingEqual(base, copyG) {
				t.Fatalf("citationGroundingEqual ignored drift in %s", tc.name)
			}
		})
	}
}

func buildParityGoldenNone() citationGroundingParityGolden {
	report := guidance.CoordinatorCompletionReport{Synthesis: "Summary only"}
	ev := guidance.CloseoutEvidence{Ledger: evidence.Ledger{}}
	eval := guidance.EvaluateCloseoutCitations(evidence.CitationRoots{}, "implement_synthesis", report, ev)
	grounding := guidance.BuildCloseoutCitationGrounding(evidence.CitationRoots{}, "implement_synthesis", report, ev, eval)
	return citationGroundingParityGolden{
		HadTraceableWork: false,
		Grounding:        derefGrounding(grounding),
	}
}

func buildParityGoldenGrounded(t *testing.T) citationGroundingParityGolden {
	t.Helper()
	root := t.TempDir()
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "read", ID: "c1", Args: map[string]any{"path": "src/a.go"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Outcome: api.ToolResultOutcomeCompleted,
			Content: `{"path":"src/a.go","content":"1|package a","offset":1,"end_line":1}`,
		}},
	}
	ev := guidance.CloseoutEvidence{Ledger: evidence.NamespaceLedger(ledgertest.BuildFromMessages(root, msgs), "leg-a")}
	report := guidance.CoordinatorCompletionReport{
		Synthesis: "Updated handler",
		CitedEvidence: []guidance.CoordinatorCitedEvidence{{
			Path: "src/a.go", Line: 1, Excerpt: "package a",
		}},
	}
	eval := guidance.EvaluateCloseoutCitations(evidence.CitationRoots{ProjectDir: root}, "implement_synthesis", report, ev)
	grounding := guidance.BuildCloseoutCitationGrounding(evidence.CitationRoots{ProjectDir: root}, "implement_synthesis", report, ev, eval)
	return citationGroundingParityGolden{
		HadTraceableWork: true,
		Grounding:        derefGrounding(grounding),
	}
}

func derefGrounding(g *api.CitationGrounding) api.CitationGrounding {
	if g == nil {
		return api.CitationGrounding{}
	}
	return *g
}

func citationGroundingEqual(a, b api.CitationGrounding) bool {
	return reflect.DeepEqual(a, b)
}

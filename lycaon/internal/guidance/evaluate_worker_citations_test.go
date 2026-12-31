package guidance_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvaluateWorkerCitations_barePathFindingBlocks(t *testing.T) {
	ev := ledgertest.BuildFromMessages("", nil)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Path: "internal/foo.go"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
		t.Fatalf("eval = %+v want bare path finding blocked", eval)
	}
}

func TestEvaluateWorkerCitations_groundedFinding(t *testing.T) {
	readJSON := fmt.Sprintf(`{"path":"f.go","content":%q,"offset":42,"end_line":42,"limit":1}`, hostmarker.FormatNumberedLines([]string{"return nil"}, 42))
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "read", ID: "c1", Args: map[string]any{"path": "f.go", "offset": 42, "limit": 1}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: readJSON}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Path: "f.go", Evidence: "read#1", Line: 42, Excerpt: "return nil"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != "" {
		t.Fatalf("eval = %+v want pass", eval)
	}
}

func TestEvaluateWorkerCitations_unknownHandle(t *testing.T) {
	ev := ledgertest.BuildFromMessages("", nil)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Path: "never.go", Line: 1, Excerpt: "package never"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestEvaluateWorkerCitations_excerptMismatch(t *testing.T) {
	readJSON := `{"path":"f.go","content":"42|  return nil","offset":42,"end_line":42,"limit":1}`
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "read", ID: "c1", Args: map[string]any{"path": "f.go", "offset": 42, "limit": 1}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: readJSON}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Path: "f.go", Evidence: "read#1", Line: 42, Excerpt: "return 1"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
		t.Fatalf("eval = %+v want %q for mismatched excerpt", eval, policycode.WorkerEvidenceHandleUnknown)
	}
	if len(eval.Resolutions) != 1 || eval.Resolutions[0].Verdict != evidence.VerdictUnverifiable {
		t.Fatalf("resolved = %+v want unverifiable", eval.Resolutions)
	}
}

// mcpEvidence builds a ledger from one user-added MCP tool call whose opaque body
// grounds by verbatim substring, for any worker agent type.
func mcpEvidence(t *testing.T) (evidence.Ledger, string) {
	t.Helper()
	const body = `{"finding":"hardcoded token in config","severity":"high"}`
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "mcp_acme_scan_query", ID: "c1", Args: map[string]any{"q": "tokens"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	handles := evidence.HandlesSorted(ev)
	if len(handles) == 0 {
		t.Fatal("expected an MCP handle for mcp_acme_scan_query")
	}
	return ev, handles[0]
}

func TestEvaluateWorkerCitations_mcpOpaqueGrounded(t *testing.T) {
	ev, handle := mcpEvidence(t)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: handle, Excerpt: "hardcoded token in config"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != "" {
		t.Fatalf("eval = %+v want pass for verbatim MCP excerpt", eval)
	}
}

func TestEvaluateWorkerCitations_mcpOpaqueExcerptMismatch(t *testing.T) {
	ev, handle := mcpEvidence(t)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: handle, Excerpt: "fabricated finding never returned by the tool"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code == "" {
		t.Fatalf("eval = %+v want typed refusal for absent excerpt on opaque MCP record", eval)
	}
	if len(eval.Resolutions) != 1 || eval.Resolutions[0].Verdict != evidence.VerdictUnverifiable {
		t.Fatalf("resolved = %+v want unverifiable", eval.Resolutions)
	}
	// Bare handle without a fabricated excerpt remains traced.
	bare := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: handle},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if bare.Code != "" || len(bare.Resolutions) != 1 || bare.Resolutions[0].Verdict != evidence.VerdictTraced {
		t.Fatalf("bare = %+v want non-blocking traced", bare)
	}
}

func TestEvaluateWorkerCitations_urlNotObserved(t *testing.T) {
	body := `{"url":"https://docs.example.com/a","content":"ok"}`
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "fetch_url", ID: "c1", Args: map[string]any{"url": "https://docs.example.com/a"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, nil, []string{"https://docs.example.com/b"}, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.WorkerUrlNotObserved.String() {
		t.Fatalf("eval = %+v", eval)
	}
}

func TestGroundingHintData_observedPaths(t *testing.T) {
	ev := evidenceWithObservedPaths("a.go", "b.go", "c.go")
	data := guidance.GroundingHintData(nil, ev)
	if data["observed_paths_count"] != 3 {
		t.Fatalf("data = %+v", data)
	}
	if data["observed_paths_sample"] == "" {
		t.Fatal("expected observed_paths_sample")
	}
	if handles, _ := data["observed_handles_sample"].(string); len(strings.Split(handles, ", ")) != 3 || data["observed_handles_omitted"] != 0 {
		t.Fatalf("expected exact observed handles, data = %+v", data)
	}
}

func TestGroundingHintData_observedURLs(t *testing.T) {
	body := `{"url":"https://docs.example.com/a","content":"ok"}`
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "fetch_url", ID: "c1", Args: map[string]any{"url": "https://docs.example.com/a"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	data := guidance.GroundingHintData(nil, ev)
	if data["observed_urls_count"] != 1 {
		t.Fatalf("data = %+v", data)
	}
	if data["observed_urls_sample"] == "" {
		t.Fatal("expected observed_urls_sample")
	}
}

func TestLedgerHasSurveyHandle(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "grep", ID: "c1", Args: map[string]any{"path": ".", "pattern": "x"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: `{}`}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	if !guidance.LedgerHasSurveyHandle(ev) {
		t.Fatal("expected survey handle")
	}
}

func TestEvaluateWorkerCitations_visualIntentIsSurfaceUngrounded(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "render_view", ID: "c1", Args: map[string]any{"markup": "<div/>"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: `{"mime":"image/png"}`}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: "render#1", Line: 1, Excerpt: "image/png"},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.SurfaceClaimUngrounded.String() {
		t.Fatalf("eval = %+v want %s", eval, policycode.SurfaceClaimUngrounded)
	}
}

func TestEvaluateWorkerCitations_pageMeasureUngrounded(t *testing.T) {
	page := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "capture_page", map[string]any{"url": "http://x"}, evidence.ToolOutput{Body: `{"log":["ok"],"snapshot":{"role":"document"}}`})
	ev := evidence.Ledger{Handles: map[string]evidence.Record{"page#1": page}}
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: "page#1", Line: 1, Excerpt: `"width": 120`},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.PageMeasureUngrounded.String() {
		t.Fatalf("eval = %+v want %s", eval, policycode.PageMeasureUngrounded)
	}

	geom := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "measure_page", map[string]any{"selectors": []any{"#box-a"}}, evidence.ToolOutput{Body: `{"elements":[{"selector":"#box-a","rect":{"width":120}}]}`})
	ev2 := evidence.Ledger{Handles: map[string]evidence.Record{
		"page#1":          page,
		"page_geometry#1": geom,
	}}
	eval = guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: "page_geometry#1", Line: 1, Excerpt: `"width":120`},
	}, nil, guidance.WorkerNarrativeInput{}, ev2)
	if eval.Code != "" {
		t.Fatalf("geometry cite should ground; got %+v", eval)
	}
}

func TestEvaluateSurfaceClaimComplete_renderWithoutPage(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "render_view", ID: "c1", Args: map[string]any{"markup": "<div/>"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: `{"mime":"image/png"}`}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	code, offenders := guidance.EvaluateSurfaceClaimComplete("complete", ev)
	if code != policycode.SurfaceClaimUngrounded.String() {
		t.Fatalf("code = %q want %s", code, policycode.SurfaceClaimUngrounded)
	}
	if len(offenders) == 0 {
		t.Fatal("expected render handle offenders")
	}
	code, _ = guidance.EvaluateSurfaceClaimComplete("partial", ev)
	if code != "" {
		t.Fatalf("partial legs must not block; got %q", code)
	}
}

func TestEvaluateSurfaceClaimComplete_pageSatisfies(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "render_view", ID: "c1", Args: map[string]any{"markup": "<div/>"}},
			{Name: "capture_page", ID: "c2", Args: map[string]any{"url": "http://127.0.0.1/"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: `{"mime":"image/png"}`}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: `{"state":{},"snapshot":{},"log":[]}`}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	code, _ := guidance.EvaluateSurfaceClaimComplete("complete", ev)
	if code != "" {
		t.Fatalf("page capture should satisfy; got %q", code)
	}
}

func TestEvaluateSurfaceClaimComplete_tuiSatisfies(t *testing.T) {
	render := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "render_view", nil, evidence.ToolOutput{Body: `{"ok":true}`})
	tui := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "terminal_snapshot", map[string]any{"id": "pty-1"},
		evidence.ToolOutput{Body: `{"surface":"tui","state":{},"snapshot":{"lines":["TITLE"]},"log":[]}`})
	ev := evidence.Ledger{Handles: map[string]evidence.Record{
		"render#1": render,
		"tui#1":    tui,
	}}
	code, _ := guidance.EvaluateSurfaceClaimComplete("complete", ev)
	if code != "" {
		t.Fatalf("tui surface_snapshot should satisfy; got %q", code)
	}
}

func TestEvaluateSurfaceClaimComplete_sealedCommandTerminalCaptureSatisfies(t *testing.T) {
	msgs := []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "command", ID: "c1", Args: map[string]any{
				"command":          "./ntphealth -timeout 5s",
				"terminal_capture": map[string]any{},
			}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Outcome: api.ToolResultOutcomeCompleted,
			Content: `{"ok":true,"terminal_capture":{"surface":"tui","state":{},"snapshot":{"lines":["4 succeeded"]}}}`,
		}},
	}
	ev := ledgertest.BuildFromMessages("", msgs)
	if _, ok := evidence.ResolveHandle(ev, "tui#1"); !ok {
		t.Fatalf("sealed command capture did not mint tui evidence: %v", evidence.HandlesSorted(ev))
	}
	code, _ := guidance.EvaluateSurfaceClaimComplete("complete", ev)
	if code != "" {
		t.Fatalf("sealed command terminal capture should satisfy; got %q", code)
	}
}

func TestPrependHandleTag(t *testing.T) {
	got := guidance.PrependHandleTag("body", "read#1")
	if got != "[read#1]\nbody" {
		t.Fatalf("got %q", got)
	}
}

// A layout number absent from the cited page capture is PAGE_MEASURE_UNGROUNDED
// even when unrelated page_geometry records exist elsewhere in the session.
func TestEvaluateWorkerCitations_pageMeasureFabricatedWithGeometryPresent(t *testing.T) {
	page := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "capture_page", map[string]any{"url": "http://x"}, evidence.ToolOutput{Body: `{"log":["ok"],"snapshot":{"role":"document"}}`})
	geom := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "measure_page", map[string]any{"selectors": []any{"#box-a"}}, evidence.ToolOutput{Body: `{"elements":[{"selector":"#box-a","rect":{"width":120}}]}`})
	ev := evidence.Ledger{Handles: map[string]evidence.Record{
		"page#1":          page,
		"page_geometry#1": geom,
	}}
	// 132 is in neither record: the worker read it off the screenshot.
	eval := guidance.EvaluateWorkerCitations(evidence.CitationRoots{}, []guidance.WorkerFindingInput{
		{Evidence: "page#1", Line: 1, Excerpt: `"width": 132`},
	}, nil, guidance.WorkerNarrativeInput{}, ev)
	if eval.Code != policycode.PageMeasureUngrounded.String() {
		t.Fatalf("eval = %+v want %s for a figure present in no evidence record", eval, policycode.PageMeasureUngrounded)
	}
}

func TestEvaluateWorkerCitations_surfaceSnapshotRefusalScope(t *testing.T) {
	tui := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "terminal_snapshot", map[string]any{"id": "pty-1"},
		evidence.ToolOutput{Body: `{"surface":"tui","state":{},"snapshot":{"lines":["4 tests succeeded"]},"log":[]}`})
	page := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "capture_page", map[string]any{"url": "http://127.0.0.1/"},
		evidence.ToolOutput{Body: `{"log":["ok"],"snapshot":{"role":"document","name":"Settings Dashboard"}}`})
	geom := evidence.BuildEvidenceRecord(evidence.CitationRoots{ProjectDir: "/tmp/proj"}, "measure_page", map[string]any{"selectors": []any{"#box"}},
		evidence.ToolOutput{Body: `{"elements":[{"selector":"#box","rect":{"width":120}}]}`})
	ev := evidence.Ledger{Handles: map[string]evidence.Record{
		"tui#1":           tui,
		"page#1":          page,
		"page_geometry#1": geom,
	}}

	cases := []struct {
		name     string
		finding  guidance.WorkerFindingInput
		wantCode string
	}{
		{
			name:     "terminal text right",
			finding:  guidance.WorkerFindingInput{Evidence: "tui#1", Line: 1, Excerpt: "4 tests succeeded"},
			wantCode: "",
		},
		{
			name:     "terminal text wrong uses ordinary refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "tui#1", Line: 1, Excerpt: "9 tests failed"},
			wantCode: policycode.WorkerEvidenceHandleUnknown.String(),
		},
		{
			name:     "page text right",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "Settings Dashboard"},
			wantCode: "",
		},
		{
			name:     "page text wrong uses ordinary refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "Missing Banner Heading"},
			wantCode: policycode.WorkerEvidenceHandleUnknown.String(),
		},
		{
			name:     "page width right",
			finding:  guidance.WorkerFindingInput{Evidence: "page_geometry#1", Line: 1, Excerpt: `"width":120`},
			wantCode: "",
		},
		{
			name:     "page width wrong on page capture uses page measure refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: `"width": 120`},
			wantCode: policycode.PageMeasureUngrounded.String(),
		},
		{
			name:     "page percentage wrong on page capture uses page measure refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "width is 50%"},
			wantCode: policycode.PageMeasureUngrounded.String(),
		},
		{
			name:     "page direct inches wrong on page capture uses page measure refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "margin is 5in"},
			wantCode: policycode.PageMeasureUngrounded.String(),
		},
		{
			name:     "page ordinary text with spaced in uses ordinary refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "done in 5 in total"},
			wantCode: policycode.WorkerEvidenceHandleUnknown.String(),
		},
		{
			name:     "page ticket number is not a hex color",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "See ticket #1234 and PR #4943"},
			wantCode: policycode.WorkerEvidenceHandleUnknown.String(),
		},
		{
			name:     "page real hex color uses page measure refusal",
			finding:  guidance.WorkerFindingInput{Evidence: "page#1", Line: 1, Excerpt: "header uses #ff00aa"},
			wantCode: policycode.PageMeasureUngrounded.String(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eval := guidance.EvaluateWorkerCitations(
				evidence.CitationRoots{},
				[]guidance.WorkerFindingInput{tc.finding},
				nil,
				guidance.WorkerNarrativeInput{},
				ev,
			)
			if eval.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (eval=%+v)", eval.Code, tc.wantCode, eval)
			}
		})
	}
}

func TestEvaluateWorkerCitationsReportsURLOffendersAlongsidePathOffenders(t *testing.T) {
	ev := ledgertest.BuildFromMessages("", nil)
	eval := guidance.EvaluateWorkerCitations(
		evidence.CitationRoots{},
		[]guidance.WorkerFindingInput{
			{Path: "unobserved.go", Line: 10, Excerpt: "foo bar baz qux"},
		},
		[]string{"https://example.com/unobserved"},
		guidance.WorkerNarrativeInput{},
		ev,
	)
	if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
		t.Fatalf("eval.Code = %q want %s", eval.Code, policycode.WorkerEvidenceHandleUnknown)
	}
	if len(eval.UnobservedURLs) != 1 || eval.UnobservedURLs[0] != "https://example.com/unobserved" {
		t.Fatalf("eval.UnobservedURLs = %v want [https://example.com/unobserved]", eval.UnobservedURLs)
	}
}

func TestGroundingHintData_prefersRecentHandlesAndOffenderTool(t *testing.T) {
	var records []evidence.Record
	for i := 1; i <= 10; i++ {
		records = append(records, evidence.Record{Handle: fmt.Sprintf("command#%d", i), Kind: "command", SourceTool: "command"})
	}
	for i := 1; i <= 3; i++ {
		records = append(records, evidence.Record{Handle: fmt.Sprintf("edit#%d", i), Kind: "edit", SourceTool: "edit"})
	}
	for i := 1; i <= 8; i++ {
		records = append(records, evidence.Record{Handle: fmt.Sprintf("page#%d", i), Kind: "page", SourceTool: "capture_page"})
	}
	for i := 1; i <= 5; i++ {
		records = append(records, evidence.Record{Handle: fmt.Sprintf("read#%d", i), Kind: "read", SourceTool: "read"})
		records = append(records, evidence.Record{Handle: fmt.Sprintf("write#%d", i), Kind: "write", SourceTool: "write"})
	}
	records = append(records, evidence.Record{Handle: "verify#12", Kind: "verify", SourceTool: "verify"})

	ev := evidence.AssembleLedger(records)
	data := guidance.GroundingHintData(nil, ev)
	sample, _ := data["observed_handles_sample"].(string)
	for _, want := range []string{"verify#12", "command#10", "page#8", "read#5", "write#5", "edit#3"} {
		if !strings.Contains(sample, want) {
			t.Fatalf("observed_handles_sample = %q, missing recent handle %s", sample, want)
		}
	}
	if strings.Contains(sample, "command#1,") {
		t.Fatalf("observed_handles_sample = %q, still led with oldest command#1", sample)
	}

	targeted := guidance.GroundingHintData([]string{"capture_page#8"}, ev)
	targetedSample, _ := targeted["observed_handles_sample"].(string)
	if !strings.HasPrefix(targetedSample, "page#8") {
		t.Fatalf("targeted observed_handles_sample = %q, want page#8 first for capture_page#8 offender", targetedSample)
	}
}

// A bare handle with a path names the file in its own project folder.
func TestEvaluateWorkerCitations_handleKeepsTheProjectFolder(t *testing.T) {
	roots := evidence.CitationRoots{ActiveRootID: "p", Roots: []projectroot.RootRef{
		{ID: "p", Label: "app", Path: t.TempDir(), IsPrimary: true},
		{ID: "s", Label: "shared", Path: t.TempDir()},
	}}
	var records []evidence.Record
	for i, path := range []string{"@shared/main.go", "main.go"} {
		rec := evidence.BuildEvidenceRecord(roots, "read", map[string]any{"path": path},
			evidence.ToolOutput{Body: fmt.Sprintf(`{"path":%q,"content":%q,"offset":1,"end_line":1}`, path, hostmarker.FormatNumberedLines([]string{"package main"}, 1))})
		rec.Handle = evidence.FormatHandle("read", i+1)
		records = append(records, rec)
	}
	ev := evidence.AssembleLedger(records)
	for _, tc := range []struct {
		path     string
		grounded bool
	}{{"@shared/main.go", true}, {"main.go", false}} {
		eval := guidance.EvaluateWorkerCitations(roots, []guidance.WorkerFindingInput{{Path: tc.path, Evidence: "read#1"}},
			nil, guidance.WorkerNarrativeInput{}, ev)
		if (eval.Code == "") != tc.grounded {
			t.Fatalf("read#1 cited for %s = %+v, want grounded %v", tc.path, eval, tc.grounded)
		}
	}
}

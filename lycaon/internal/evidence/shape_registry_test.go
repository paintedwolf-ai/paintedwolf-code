package evidence_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestShapeRegistryRegistersAllShapes(t *testing.T) {
	reg := evidence.DefaultShapeRegistry()
	for _, id := range []string{
		evidence.ShapeFileRegion, evidence.ShapeURL, evidence.ShapeCommand, evidence.ShapeArtifact, evidence.ShapeOpaque,
		evidence.ShapeStructuredEvent, evidence.ShapeVisual, evidence.ShapeSurfaceSnapshot, evidence.ShapePageGeometry,
	} {
		if _, ok := reg.Lookup(id); !ok {
			t.Fatalf("missing shape %q in registry", id)
		}
	}
}

func TestShapeRegistryUnknownShapeNotVerified(t *testing.T) {
	rec := evidence.Record{Kind: "read", Shape: "unknown_shape"}
	ok, reason := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: "anything long enough"})
	if ok {
		t.Fatal("unknown shape must not verify")
	}
	if reason != "" {
		t.Fatalf("reason = %q want empty", reason)
	}
}

func TestBuildLedgerFromTranscriptStampsShape(t *testing.T) {
	ev := ledgertest.BuildFromMessages("", []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "read", ID: "c1", Args: map[string]any{"path": "a.go"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: "x"}},
	})
	rec, ok := evidence.ResolveHandle(ev, "read#1")
	if !ok || rec.Shape != evidence.ShapeFileRegion {
		t.Fatalf("rec = %+v ok=%v", rec, ok)
	}
}

func TestOperationalToolsProduceFirstClassStructuredEvidence(t *testing.T) {
	tests := []struct {
		tool, handle, shape, surface string
	}{
		{tool: "secret_generate", handle: "secret_lifecycle#1", shape: evidence.ShapeStructuredEvent},
		{tool: "http_request", handle: "http_response#1", shape: evidence.ShapeSurfaceSnapshot, surface: evidence.SurfaceHTTP},
		{tool: "terminal_send", handle: "terminal_session#1", shape: evidence.ShapeSurfaceSnapshot, surface: evidence.SurfaceTUI},
	}
	for _, tc := range tests {
		t.Run(tc.tool, func(t *testing.T) {
			body := `{"outcome":"accepted","value_disclosed":false}`
			ev := ledgertest.BuildFromMessages("", []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{Name: tc.tool, ID: "c1", Args: map[string]any{}}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
			})
			rec, ok := evidence.ResolveHandle(ev, tc.handle)
			if !ok || rec.Shape != tc.shape || rec.Surface != tc.surface || rec.Fidelity != evidence.FidelityStructured {
				t.Fatalf("record = %+v ok=%v", rec, ok)
			}
			if !evidence.ExcerptMatchesHandle(ev, tc.handle, "", 0, "value_disclosed") {
				t.Fatal("structured result body must support a typed excerpt citation")
			}
		})
	}
}

func TestVerbatimTrivialityFloor(t *testing.T) {
	ev := ledgertest.BuildFromMessages("", []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "read", ID: "c1", Args: map[string]any{"path": "f.go"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Outcome: api.ToolResultOutcomeCompleted,
			Content: fmt.Sprintf(`{"path":"f.go","content":%q,"offset":1,"end_line":1,"limit":1}`, hostmarker.FormatNumberedLines([]string{"if x"}, 1)),
		}},
	})
	if evidence.ExcerptMatchesHandle(ev, "read#1", "f.go", 1, "if") {
		t.Fatal("sub-min-span excerpt must not verify")
	}
}

func TestFileRegionNormalizerFoldsSeparators(t *testing.T) {
	shape, ok := evidence.DefaultShapeRegistry().Lookup(evidence.ShapeFileRegion)
	if !ok {
		t.Fatal("missing file_region shape")
	}
	got := shape.Normalizer.Normalize(`.\foo\bar.go`)
	if got != "foo/bar.go" {
		t.Fatalf("Normalize = %q want foo/bar.go", got)
	}
}

func TestVerifyURLObserved(t *testing.T) {
	body := `{"url":"https://docs.example.com/a","content":"ok"}`
	ev := ledgertest.BuildFromMessages("", []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "fetch_url", ID: "c1", Args: map[string]any{"url": "https://docs.example.com/a"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
	})
	if !evidence.VerifyURLObserved(ev, "https://docs.example.com/a") {
		t.Fatal("expected url observed")
	}
	if evidence.VerifyURLObserved(ev, "https://docs.example.com/b") {
		t.Fatal("expected url not observed")
	}
}

func TestVerifyURLObservedForOpaqueMCPURL(t *testing.T) {
	want := "https://docs.example.com/from-mcp"
	body := `{"result":{"url":"` + want + `"}}`
	for _, structured := range []bool{false, true} {
		output := evidence.ToolOutput{Body: body}
		if structured {
			output.MCP = &evidence.MCPContent{StructuredBytes: len(body)}
		}
		rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "mcp_custom_fetch", nil, output)
		rec.Handle = evidence.FormatHandle(rec.Kind, 1)
		ev := evidence.AssembleLedger([]evidence.Record{rec})
		if rec.Shape != evidence.ShapeOpaque || evidence.VerifyURLObserved(ev, want) != structured {
			t.Fatalf("structured=%v, shape=%v, observed=%v", structured, rec.Shape, evidence.ObservedURLsForRecord(rec))
		}
	}
}

func TestVerifyURLObservedIncludesEverySearchResult(t *testing.T) {
	body := `{"results":[` +
		`{"url":"https://github.com/cowrie/cowrie","title":"Cowrie"},` +
		`{"url":"https://medium.com/@fa.ouardirhi/cowrie-honeypot-in-action","title":"In Action"},` +
		`{"url":"https://docs.cowrie.org/","title":"Docs"}` +
		`],"provider":"brave"}`
	ev := ledgertest.BuildFromMessages("", []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "web_search", ID: "c1", Args: map[string]any{"query": "shell simulator uses"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
	})
	for _, want := range []string{
		"https://github.com/cowrie/cowrie",
		"https://medium.com/@fa.ouardirhi/cowrie-honeypot-in-action",
		"https://docs.cowrie.org/",
	} {
		if !evidence.VerifyURLObserved(ev, want) {
			t.Fatalf("expected search result %q observed", want)
		}
	}
	if evidence.VerifyURLObserved(ev, "https://example.com/never-returned") {
		t.Fatal("a URL absent from the result body must not ground")
	}
}

func TestVerifyURLObservedIgnoresFetchBodyLinks(t *testing.T) {
	body := `{"url":"https://example.com/page","content":"see also https://example.com/other and https://third.example/x"}`
	ev := ledgertest.BuildFromMessages("", []api.Message{
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{Name: "fetch_url", ID: "c1", Args: map[string]any{"url": "https://example.com/page"}},
		}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: body}},
	})
	if !evidence.VerifyURLObserved(ev, "https://example.com/page") {
		t.Fatal("the fetched page URL must ground")
	}
	for _, href := range []string{"https://example.com/other", "https://third.example/x"} {
		if evidence.VerifyURLObserved(ev, href) {
			t.Fatalf("incidental body href %q must not ground from a fetch_url", href)
		}
	}
}

// A read page's links are known as displayed, apart from the sources the chat
// read, and that standing survives the store round trip.
func TestStandingOfURLSeparatesSourcesFromDisplayedLinks(t *testing.T) {
	body := "# Page\n\nsee also https://example.com/other?p=2 and [x](https://third.example/x)\n"
	rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "fetch_url", map[string]any{"url": "https://example.com/page"}, evidence.ToolOutput{Body: body})
	rec.Handle = "web#1"
	restored := evidence.Record{Handle: rec.Handle, Kind: rec.Kind, Shape: rec.Shape, URL: rec.URL}
	evidence.ApplyRecordAux(&restored, evidence.CloneRecordForStore(rec))
	search := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "web_search", map[string]any{"query": "q"}, evidence.ToolOutput{Body: `{"results":[{"url":"https://hit.example/a","title":"A"}]}`})
	search.Handle = "web#2"

	for name, page := range map[string]evidence.Record{"built": rec, "restored": restored} {
		ev := evidence.Ledger{Handles: map[string]evidence.Record{page.Handle: page, search.Handle: search}}
		for address, want := range map[string]evidence.URLStanding{
			"https://example.com/page":      evidence.URLSource,
			"https://hit.example/a":         evidence.URLSource,
			"https://example.com/other?p=2": evidence.URLDisplayed,
			"https://third.example/x":       evidence.URLDisplayed,
			"https://example.com/other":     evidence.URLUnknown,
			"https://example.com/other?p=3": evidence.URLUnknown,
			"https://third.example/":        evidence.URLUnknown,
			"":                              evidence.URLUnknown,
		} {
			if got := evidence.StandingOfURL(ev, address); got != want {
				t.Errorf("%s: StandingOfURL(%q) = %d, want %d", name, address, got, want)
			}
			if cited := evidence.VerifyURLObserved(ev, address); cited != (want == evidence.URLSource) {
				t.Errorf("%s: %q grounds a citation = %v", name, address, cited)
			}
		}
	}
}

func TestVerificationAndOverlayOutcomesProduceCitableReceipts(t *testing.T) {
	for _, tc := range []struct{ tool, handle, body string }{
		{"verify", "command#1", `{"outcome":"passed","command":"python3 -m unittest","exit_code":0}`},
		{"verify", "command#1", `{"outcome":"failed","command":"python3 -m unittest","exit_code":1}`},
		{"preview_overlay", "overlay_receipt#1", `{"job_id":"job","mode":"preview","merge_status":"pending","paths":["status.py"]}`},
		{"promote_overlay", "overlay_receipt#1", `[host:overlay-promote-event] {"job_id":"job","mode":"merge","merge_status":"merged","applied":["status.py"]}`},
		{"reject_overlay", "overlay_receipt#1", `{"job_id":"job","merge_status":"rejected"}`},
	} {
		t.Run(tc.tool+tc.body, func(t *testing.T) {
			ev := ledgertest.BuildFromMessages("", []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{Name: tc.tool, ID: "call", Args: map[string]any{}}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Content: tc.body}},
			})
			rec, ok := evidence.ResolveHandle(ev, tc.handle)
			if !ok || rec.Shape != evidence.ShapeCommand || rec.SourceTool != tc.tool || rec.IsGate() {
				t.Fatalf("outcome receipt = %+v, found=%v", rec, ok)
			}
			if !evidence.ExcerptMatchesHandle(ev, tc.handle, "", 0, tc.body) {
				t.Fatal("receipt lost the recorded outcome")
			}
			if slices.Contains(evidence.ObservedPathsSorted(ev), "status.py") {
				t.Fatal("operation receipt invented a file observation")
			}
			child := evidence.NamespaceLedger(ev, "worker")
			if _, ok := evidence.ResolveHandle(child, "worker:"+tc.handle); !ok {
				t.Fatal("worker outcome lost its scoped citation handle")
			}
		})
	}
}

// AC-MID-18: a dispatch is a structured event carrying worker identity and status,
// never a file observation.
func TestDispatchToolsRecordTaskEvidence(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"task"} {
		rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, tool, map[string]any{"path": "ignored.go"}, evidence.ToolOutput{Body: `{"job_id":"w1","status":"enqueued"}`})
		if rec.Kind != evidence.KindTask || rec.Shape != evidence.ShapeStructuredEvent || rec.Survey || rec.Path != "" {
			t.Fatalf("%s record = %+v", tool, rec)
		}
		if body := strings.Join(rec.Body, "\n"); !strings.Contains(body, `"job_id":"w1"`) || !strings.Contains(body, `"status":"enqueued"`) {
			t.Fatalf("%s record lost worker identity or status: %q", tool, body)
		}
	}
}

package evidence

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestNamespaceLedgerCarriesDamagedRecordMarksAcrossUnionAndNesting(t *testing.T) {
	damaged := Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      ShapeFileRegion,
		SourceTool: "read",
		Path:       "damaged.go",
		LineRanges: []LineRange{{Start: 4, End: 4}},
		Body:       []string{"4: damaged line"},
	}
	healthy := Record{
		Handle:     "read#2",
		Kind:       "read",
		Shape:      ShapeFileRegion,
		SourceTool: "read",
		Path:       "healthy.go",
		LineRanges: []LineRange{{Start: 9, End: 9}},
		Body:       []string{"9: healthy line"},
	}
	leg := AssembleLedgerWithUnavailable(
		[]Record{damaged, healthy},
		map[string]struct{}{"read#1": {}},
	)

	// Single-level union through NamespaceLedger + MergeLedger.
	joined := InitLedger()
	MergeLedger(&joined, NamespaceLedger(leg, "worker_a"))

	if !joined.BodyUnavailable("worker_a:read#1") {
		t.Fatalf("expected worker_a:read#1 to remain marked unavailable after NamespaceLedger+MergeLedger")
	}
	if joined.BodyUnavailable("worker_a:read#2") {
		t.Fatalf("expected worker_a:read#2 to remain healthy")
	}
	if ok, reason := VerifyHandle(joined, "worker_a:read#1", Claim{
		Handle:  "worker_a:read#1",
		Path:    "damaged.go",
		Line:    4,
		Excerpt: "damaged line",
	}); ok || reason != VerifyReasonBodyUnavailable {
		t.Fatalf("VerifyHandle(worker_a:read#1) = (%v, %q), want (false, %q)", ok, reason, VerifyReasonBodyUnavailable)
	}
	if ok, reason := VerifyHandle(joined, "worker_a:read#2", Claim{
		Handle:  "worker_a:read#2",
		Path:    "healthy.go",
		Line:    9,
		Excerpt: "healthy line",
	}); !ok {
		t.Fatalf("expected healthy handle worker_a:read#2 to verify, got reason=%q", reason)
	}

	// Nested NamespaceLedger + MergeLedger.
	nested := InitLedger()
	MergeLedger(&nested, NamespaceLedger(NamespaceLedger(leg, "inner"), "outer"))
	if !nested.BodyUnavailable("outer:inner:read#1") {
		t.Fatalf("expected outer:inner:read#1 to remain marked unavailable after nested NamespaceLedger")
	}
	if nested.BodyUnavailable("outer:inner:read#2") {
		t.Fatalf("expected outer:inner:read#2 to remain healthy after nested NamespaceLedger")
	}
	if ok, reason := VerifyHandle(nested, "outer:inner:read#1", Claim{
		Handle:  "outer:inner:read#1",
		Path:    "damaged.go",
		Line:    4,
		Excerpt: "damaged line",
	}); ok || reason != VerifyReasonBodyUnavailable {
		t.Fatalf("VerifyHandle(outer:inner:read#1) = (%v, %q), want (false, %q)", ok, reason, VerifyReasonBodyUnavailable)
	}
	if ok, reason := VerifyHandle(nested, "outer:inner:read#2", Claim{
		Handle:  "outer:inner:read#2",
		Path:    "healthy.go",
		Line:    9,
		Excerpt: "healthy line",
	}); !ok {
		t.Fatalf("expected healthy nested handle outer:inner:read#2 to verify, got reason=%q", reason)
	}
}

func TestObservedCitationsSkipsDamagedRecordsInMixedSet(t *testing.T) {
	damaged := Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      ShapeFileRegion,
		SourceTool: "read",
		Path:       "secret/damaged.go",
		LineRanges: []LineRange{{Start: 10, End: 10}},
		URL:        "https://damaged.example/secret",
		Body:       []string{"damaged"},
	}
	healthy := Record{
		Handle:     "read#2",
		Kind:       "read",
		Shape:      ShapeFileRegion,
		SourceTool: "read",
		Path:       "healthy.go",
		LineRanges: []LineRange{{Start: 5, End: 5}},
		URL:        "https://healthy.example/ok",
		Body:       []string{"healthy"},
	}
	ev := AssembleLedgerWithUnavailable(
		[]Record{damaged, healthy},
		map[string]struct{}{"read#1": {}},
	)

	got := ObservedCitations(ev)
	want := []ObservedCitation{
		{Token: "healthy.go:5", Path: "healthy.go", Line: 5, Kind: ObservedCitationKindPathLine, Fidelity: FidelityStructured},
		{Token: "https://healthy.example/ok", URL: "https://healthy.example/ok", Kind: ObservedCitationKindURL, Fidelity: FidelityStructured},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ObservedCitations mixed set =\n%#v\nwant:\n%#v", got, want)
	}
}

func TestObservedCitationsUsesRecordedPairsNotCartesianProduct(t *testing.T) {
	rec := Record{
		Handle:          "grep#1",
		Kind:            "grep",
		Shape:           ShapeFileRegion,
		SourceTool:      "grep",
		Path:            "a.go",
		LineRanges:      []LineRange{{Start: 2, End: 2}, {Start: 7, End: 7}},
		recordPathIndex: recordPathIndex{pathsTouched: []string{"a.go", "b.go"}},
		Fidelity:        FidelityStructured,
	}
	rec.addGrepLine("a.go", 2, "match in a")
	rec.addGrepLine("b.go", 7, "match in b")

	ev := AssembleLedger([]Record{rec})
	got := ObservedCitations(ev)
	want := []ObservedCitation{
		{Token: "a.go:2", Path: "a.go", Line: 2, Kind: ObservedCitationKindPathLine, Fidelity: FidelityStructured},
		{Token: "b.go:7", Path: "b.go", Line: 7, Kind: ObservedCitationKindPathLine, Fidelity: FidelityStructured},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ObservedCitations cartesian check =\n%#v\nwant:\n%#v", got, want)
	}
}

func TestHighlightPatchingSkipsInvalidRowsAcrossAllFiveTools(t *testing.T) {
	roots := CitationRoots{}

	t.Run("read_list_grep_find", func(t *testing.T) {
		tools := []struct {
			name string
			mint func(CitationRoots, string) []Record
		}{
			{"read", ReadHighlightRecords},
			{"list_dir", ListHighlightRecords},
			{"grep", GrepHighlightRecords},
			{"find", FindHighlightRecords},
		}
		// Invalid rows at start (index 0: missing path), middle (index 2: line 0), and end (index 4: empty content).
		payload := `{"mode":"outline","highlights":[` +
			`{"path":"","line":1,"content":"invalid start"},` +
			`{"path":"a.go","line":10,"content":"valid one"},` +
			`{"path":"bad.go","line":0,"content":"invalid middle"},` +
			`{"path":"b.go","line":20,"content":"valid two"},` +
			`{"path":"c.go","line":30,"content":"   "}` +
			`]}`

		for _, tc := range tools {
			t.Run(tc.name, func(t *testing.T) {
				recs := tc.mint(roots, payload)
				if len(recs) != 2 {
					t.Fatalf("%s minted %d records, want 2", tc.name, len(recs))
				}
				handles := []string{FormatHandle(recs[0].Kind, 1), FormatHandle(recs[1].Kind, 2)}
				recs[0].Handle = handles[0]
				recs[1].Handle = handles[1]
				if pos0, ok := recs[0].SourceRowIndex(); !ok || pos0 != 1 {
					t.Fatalf("%s rec[0] SourceRowIndex = (%d, %v), want (1, true)", tc.name, pos0, ok)
				}
				if pos1, ok := recs[1].SourceRowIndex(); !ok || pos1 != 3 {
					t.Fatalf("%s rec[1] SourceRowIndex = (%d, %v), want (3, true)", tc.name, pos1, ok)
				}
				for _, mode := range []struct {
					label string
					patch func() (string, error)
				}{
					{"by_records", func() (string, error) { return PatchReadHighlightRecords(payload, recs) }},
					{"by_handles", func() (string, error) { return PatchReadHighlightHandles(payload, handles) }},
				} {
					patched, err := mode.patch()
					if err != nil {
						t.Fatalf("%s (%s): %v", tc.name, mode.label, err)
					}
					var wire struct {
						Highlights []struct {
							Handle string `json:"handle"`
							Path   string `json:"path"`
						} `json:"highlights"`
					}
					if err := json.Unmarshal([]byte(patched), &wire); err != nil {
						t.Fatalf("unmarshal patched (%s): %v", mode.label, err)
					}
					wantHandles := []string{"", handles[0], "", handles[1], ""}
					for i, want := range wantHandles {
						if wire.Highlights[i].Handle != want {
							t.Fatalf("%s (%s) row %d (path=%q) handle = %q, want %q", tc.name, mode.label, i, wire.Highlights[i].Path, wire.Highlights[i].Handle, want)
						}
					}
				}
			})
		}
	})

	t.Run("summarize", func(t *testing.T) {
		payload := `{"anchors":[` +
			`{"path":"","line":1,"excerpt":"invalid start"},` +
			`{"path":"a.go","line":10,"excerpt":"valid one"},` +
			`{"path":"bad.go","line":0,"excerpt":"invalid middle"},` +
			`{"path":"b.go","line":20,"excerpt":"valid two"},` +
			`{"path":"c.go","line":30,"excerpt":"   "}` +
			`],"pack":{"substance":[` +
			`{"path":"a.go","start_line":8,"end_line":12,"body":"10: valid one"},` +
			`{"path":"b.go","start_line":18,"end_line":22,"body":"20: valid two"}` +
			`]}}`

		recs := SummarizeAnchorHighlightRecords(roots, payload)
		if len(recs) != 2 {
			t.Fatalf("summarize minted %d records, want 2", len(recs))
		}
		handles := []string{"summarize#1", "summarize#2"}
		recs[0].Handle = handles[0]
		recs[1].Handle = handles[1]
		if pos0, ok := recs[0].SourceRowIndex(); !ok || pos0 != 1 {
			t.Fatalf("summarize rec[0] SourceRowIndex = (%d, %v), want (1, true)", pos0, ok)
		}
		if pos1, ok := recs[1].SourceRowIndex(); !ok || pos1 != 3 {
			t.Fatalf("summarize rec[1] SourceRowIndex = (%d, %v), want (3, true)", pos1, ok)
		}
		for _, mode := range []struct {
			label string
			patch func() (string, error)
		}{
			{"by_records", func() (string, error) { return PatchSummarizeAnchorRecords(payload, recs) }},
			{"by_handles", func() (string, error) { return PatchSummarizeAnchorHandles(payload, handles) }},
		} {
			patched, err := mode.patch()
			if err != nil {
				t.Fatalf("summarize (%s): %v", mode.label, err)
			}
			var wire struct {
				Anchors []struct {
					Handle string `json:"handle"`
					Path   string `json:"path"`
				} `json:"anchors"`
				Pack struct {
					Substance []struct {
						Handle string `json:"handle"`
						Path   string `json:"path"`
					} `json:"substance"`
				} `json:"pack"`
			}
			if err := json.Unmarshal([]byte(patched), &wire); err != nil {
				t.Fatalf("unmarshal patched summarize (%s): %v", mode.label, err)
			}
			wantHandles := []string{"", "summarize#1", "", "summarize#2", ""}
			for i, want := range wantHandles {
				if wire.Anchors[i].Handle != want {
					t.Fatalf("summarize (%s) anchor %d (path=%q) handle = %q, want %q", mode.label, i, wire.Anchors[i].Path, wire.Anchors[i].Handle, want)
				}
			}
			if wire.Pack.Substance[0].Handle != "summarize#1" || wire.Pack.Substance[1].Handle != "summarize#2" {
				t.Fatalf("summarize (%s) substance handles = [%q, %q], want [summarize#1, summarize#2]", mode.label, wire.Pack.Substance[0].Handle, wire.Pack.Substance[1].Handle)
			}
		}
	})
}

func TestMCPToolDeclarationsValidateHandleGrammarAndConflictingShapes(t *testing.T) {
	for _, badKind := range []string{"scan2", "Scan", "scan-1"} {
		if _, err := NewMCPToolDeclaration("mcp_srv_tool", badKind, ShapeOpaque); err == nil {
			t.Fatalf("NewMCPToolDeclaration accepted invalid kind %q that does not match HandleGrammar", badKind)
		}
	}

	b, err := LoadBinding()
	if err != nil {
		t.Fatalf("LoadBinding: %v", err)
	}
	initial := []MCPToolDeclaration{
		{ToolName: "mcp_srv_a", Kind: "scan", Shape: ShapeFileRegion},
		{ToolName: "mcp_srv_b", Kind: "scan", Shape: ShapeFileRegion},
	}
	if err := b.ReplaceMCPToolDeclarations(initial); err != nil {
		t.Fatalf("ReplaceMCPToolDeclarations with matching shapes failed: %v", err)
	}
	if got := b.ToolKind("mcp_srv_a"); got != "mcp_server_scan" {
		t.Fatalf("ToolKind(mcp_srv_a) = %q, want mcp_server_scan", got)
	}

	conflicting := []MCPToolDeclaration{
		{ToolName: "mcp_srv_a", Kind: "scan", Shape: ShapeFileRegion},
		{ToolName: "mcp_srv_b", Kind: "scan", Shape: ShapeOpaque},
	}
	if err := b.ReplaceMCPToolDeclarations(conflicting); err == nil {
		t.Fatalf("ReplaceMCPToolDeclarations accepted conflicting shapes for same kind")
	}
	// Existing valid declarations must remain intact when conflicting set is refused.
	if got := b.ShapeForToolKind("mcp_srv_a", "mcp_server_scan"); got != ShapeFileRegion {
		t.Fatalf("existing shape after refused conflict = %q, want %q", got, ShapeFileRegion)
	}
	if got := b.ToolKind("mcp_srv_b"); got != "mcp_server_scan" {
		t.Fatalf("existing mcp_srv_b kind after refused conflict = %q, want mcp_server_scan", got)
	}
}

func TestHandleForPathUsesChronologicalOrderWithLegacyFallback(t *testing.T) {
	olderRead := Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      ShapeFileRegion,
		SourceTool: "read",
		Path:       "pkg/app.go",
		Custody:    FileCustody{Seq: 1},
	}
	newerGrep := Record{
		Handle:     "grep#1",
		Kind:       "grep",
		Shape:      ShapeFileRegion,
		SourceTool: "grep",
		Path:       "pkg/app.go",
		Custody:    FileCustody{Seq: 2},
	}
	// AssembleLedger sorts ByPath by (kind, ordinal) so "read#1" follows "grep#1",
	// while byPathOrder preserves chronological order (read#1 then grep#1).
	ev := AssembleLedger([]Record{olderRead, newerGrep})
	got, ok := HandleForPath(ev, "pkg/app.go")
	if !ok || got != "grep#1" {
		t.Fatalf("HandleForPath chronological = (%q, %v), want (\"grep#1\", true)", got, ok)
	}

	// Legacy ledger with only ByPath populated (no byPathOrder) still falls back cleanly.
	legacy := Ledger{
		Handles: map[string]Record{
			"read#1": olderRead,
		},
		ByPath: map[string][]string{
			"pkg/app.go": {"read#1"},
		},
	}
	gotLegacy, ok := HandleForPath(legacy, "pkg/app.go")
	if !ok || gotLegacy != "read#1" {
		t.Fatalf("HandleForPath legacy fallback = (%q, %v), want (\"read#1\", true)", gotLegacy, ok)
	}
}

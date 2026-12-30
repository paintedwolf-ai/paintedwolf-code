package evidence

import (
	"slices"
	"testing"
)

func TestRecordUncreditedRecordKeepsCompetingReasonsAmbiguousInBothOrders(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  string
		second string
	}{
		{name: "A_then_B", first: "filtered_output", second: "missing_identity"},
		{name: "B_then_A", first: "missing_identity", second: "filtered_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessID := "rc44-competing-" + tc.name
			t.Cleanup(func() { ClearUncreditedRecords(sessID) })

			RecordUncreditedRecord(sessID, UncreditedRecordEntry{
				Turn: 1, ProgramID: "prog-1", Relation: "shared_findings", RecordID: "f1",
				Reason: tc.first, CommandHandle: "command#4",
			})
			RecordUncreditedRecord(sessID, UncreditedRecordEntry{
				Turn: 1, ProgramID: "prog-1", Relation: "shared_findings", RecordID: "f1",
				Reason: tc.second, CommandHandle: "command#4",
			})
			if got, ok := ResolveUncreditedCitation(sessID, 1, []string{"record:shared_findings/f1"}, nil); ok {
				t.Fatalf("competing reasons must stay ambiguous, got %+v", got)
			}
			if got, ok := ResolveUncreditedCitation(sessID, 1, []string{"command#4"}, nil); ok {
				t.Fatalf("competing command reasons must stay ambiguous, got %+v", got)
			}
		})
	}

	// Single unambiguous reason resolves via bare handle and handle:line form.
	const singleSess = "rc44-single-reason"
	t.Cleanup(func() { ClearUncreditedRecords(singleSess) })
	RecordUncreditedRecord(singleSess, UncreditedRecordEntry{
		Turn: 2, ProgramID: "prog-2", Relation: "shared_findings", RecordID: "f2",
		Reason: "filtered_output", CommandHandle: "command#4",
	})
	for _, pin := range []string{"command#4", "command#4:5", "record:shared_findings/f2"} {
		got, ok := ResolveUncreditedCitation(singleSess, 2, []string{pin}, nil)
		if !ok || got.Reason != "filtered_output" {
			t.Fatalf("ResolveUncreditedCitation(%q) = (%+v, %v), want reason filtered_output", pin, got, ok)
		}
	}
}

func TestResolveObservationDeliveredSourceReanchorRequiresExactBytes(t *testing.T) {
	rec := Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      ShapeFileRegion,
		SourceTool: "read",
		Path:       "pkg/main.go",
		Body:       []string{"package main", "const label = \"alpha   beta\""},
		LineRanges: []LineRange{{Start: 1, End: 2}},
		SourceDelivery: &SourceDelivery{
			ResponseID: "resp-1",
			DeliveryID: "deliv-1",
			StartLine:  1,
			EndLine:    2,
		},
	}
	ev := AssembleLedger([]Record{rec})

	// Normalized spaces differ from exact delivered bytes: must NOT re-anchor to line 2.
	inexact := ResolveObservation(CitationRoots{}, ev, "read#1", Triple{
		Path:    "pkg/main.go",
		Line:    1,
		Excerpt: `const label = "alpha beta"`,
	})
	if inexact.Verdict != VerdictUnverifiable {
		t.Fatalf("inexact spacing re-anchored delivered source: %+v", inexact)
	}

	// Exact delivered bytes re-anchor cleanly from line 1 to line 2.
	exact := ResolveObservation(CitationRoots{}, ev, "read#1", Triple{
		Path:    "pkg/main.go",
		Line:    1,
		Excerpt: `const label = "alpha   beta"`,
	})
	if exact.Verdict != VerdictMatched || exact.Line != 2 || exact.LineCorrectedFrom != 1 {
		t.Fatalf("exact delivered bytes failed to re-anchor: %+v", exact)
	}
}

func TestMaterializeScopedToNamedHandleOrNewestRecord(t *testing.T) {
	first := Record{
		Handle: "read#1", Kind: "read", Shape: ShapeFileRegion, SourceTool: "read",
		Path: "pkg/app.go", Body: []string{"1| old line"}, LineRanges: []LineRange{{Start: 1, End: 1}},
	}
	second := Record{
		Handle: "read#2", Kind: "read", Shape: ShapeFileRegion, SourceTool: "read",
		Path: "pkg/app.go", Body: []string{"1| new line"}, LineRanges: []LineRange{{Start: 1, End: 1}},
	}
	ev := AssembleLedger([]Record{first, second})

	if got := Materialize(ev, Span{Handle: "read#1", Path: "pkg/app.go", LineRanges: []LineRange{{Start: 1, End: 1}}}); !slices.Equal(got, []string{"1| old line"}) {
		t.Fatalf("Materialize(read#1) = %v, want [1| old line]", got)
	}
	if got := Materialize(ev, Span{Handle: "read#2", Path: "pkg/app.go", LineRanges: []LineRange{{Start: 1, End: 1}}}); !slices.Equal(got, []string{"1| new line"}) {
		t.Fatalf("Materialize(read#2) = %v, want [1| new line]", got)
	}
	if got := Materialize(ev, Span{Path: "pkg/app.go", LineRanges: []LineRange{{Start: 1, End: 1}}}); !slices.Equal(got, []string{"1| new line"}) {
		t.Fatalf("Materialize(path-only) = %v, want newest single record [1| new line]", got)
	}
}

func TestLineContentIndexPreservesLeadingNumberTextWhenRangeKnown(t *testing.T) {
	plain := Record{
		Handle: "read#1", Kind: "read", Shape: ShapeFileRegion, SourceTool: "read",
		Path: "NOTES.md", Body: []string{"2024: release note\nsecond line"},
		LineRanges: []LineRange{{Start: 1, End: 2}},
	}
	idx := lineContentIndex(plain, "NOTES.md")
	if idx[1] != "2024: release note" || idx[2] != "second line" {
		t.Fatalf("plain body misparsed leading number: idx=%v", idx)
	}
	if _, wrong := idx[2024]; wrong {
		t.Fatalf("leading number text created bogus line 2024: idx=%v", idx)
	}

	// Control: genuinely numbered lines strip their line-number prefixes.
	numbered := Record{
		Handle: "read#2", Kind: "read", Shape: ShapeFileRegion, SourceTool: "read",
		Path: "NOTES.md", Body: []string{"1| 2024: release note\n2| second line"},
		LineRanges: []LineRange{{Start: 1, End: 2}},
	}
	nidx := lineContentIndex(numbered, "NOTES.md")
	if nidx[1] != "2024: release note" || nidx[2] != "second line" {
		t.Fatalf("numbered body index = %v, want line 1 and 2", nidx)
	}
}

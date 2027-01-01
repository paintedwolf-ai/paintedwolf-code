package guidance

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func judgedEvidence() CloseoutEvidence {
	return CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "internal/retry.go", Body: []string{"7|retry(2)", "8|wait()"}, LineRanges: []evidence.LineRange{{Start: 7, End: 8}}},
		{Handle: "read#2", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "internal/retry.go", Body: []string{"40|stop()"}, LineRanges: []evidence.LineRange{{Start: 40, End: 40}}},
	})}
}

// A whole answer is judged by its own citations. It replaces the kept one unless that
// would cost the reader: nothing observed behind other words, or more left open.
func TestAWholeAnswerIsJudgedByItsOwnCitations(t *testing.T) {
	ev := judgedEvidence()
	opts := DraftParseOptions(evidence.CitationRoots{}, ev.Ledger)
	judge := &CloseoutJudge{SurfaceID: "implement_investigate", Evidence: ev}
	const kept = "It retries twice [internal/retry.go:7] and stops [gone.go:3]."
	for _, tc := range []struct {
		name, answer string
		reason       RepairDefectReason
	}{
		{"reworded, every citation holds", "It tries twice [internal/retry.go:7] and then stops [internal/retry.go:40].", ""},
		{"reworded, an open citation left out", "It tries twice [internal/retry.go:7].", ""},
		{"reworded, as many still open", "It tries twice [internal/retry.go:7] and stops [gone.go:4].", ""},
		{"reworded, more open", "It tries twice [internal/retry.go:7], stops [gone.go:3] and logs [gone.go:9].", RepairMoreOpen},
		{"a remark about the repair", "I corrected the citation.", RepairNothingObserved},
		{"same words, no citation", "It retries twice and stops.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retained := RetainedCloseout{Active: true}
			retained.Retain(ParseCloseoutDraft(kept, opts))
			read := ReadCloseoutReport(tc.answer, retained, false, opts, judge)
			want := tc.answer
			if tc.reason != "" {
				want = kept
				if len(read.RepairDefects) != 1 || read.RepairDefects[0].Reason != tc.reason {
					t.Fatalf("defects = %+v, want %s", read.RepairDefects, tc.reason)
				}
			} else if len(read.RepairDefects) != 0 {
				t.Fatalf("defects = %+v", read.RepairDefects)
			}
			if read.Draft.Synthesis != want {
				t.Fatalf("answer = %q, want %q", read.Draft.Synthesis, want)
			}
		})
	}
}

// The host cuts a coordinate to what its own source showed, and picks no source.
func TestTheHostNarrowsOnlyWithinTheCitedSource(t *testing.T) {
	ev := judgedEvidence()
	opts := DraftParseOptions(evidence.CitationRoots{}, ev.Ledger)
	judge := &CloseoutJudge{SurfaceID: "implement_investigate", Evidence: ev}
	for cited, want := range map[string]string{
		"internal/retry.go:7-30":          "internal/retry.go:7-8",
		"read#1:8-40":                     "read#1:8",
		"read#1:40":                       "read#1:40",
		"internal/retry.go:20":            "internal/retry.go:20",
		"gone.go:7":                       "gone.go:7",
		`internal/retry.go:7-30 "other"`:  `internal/retry.go:7-30 "other"`,
		"internal/retry.go:7,40-44":       "internal/retry.go:7,internal/retry.go:40",
		"read#1/internal/retry.go:7-30":   "read#1 internal/retry.go:7-8",
		"internal/retry.go:7-30, gone.go": "",
	} {
		read := ReadCloseoutReport("It stops ["+cited+"].", RetainedCloseout{}, false, opts, judge)
		if want == "" {
			if len(read.Draft.Issues) == 0 {
				t.Errorf("%s: a damaged group reads as whole: %q", cited, read.Draft.Synthesis)
			}
			continue
		}
		if got := strings.TrimSuffix(strings.TrimPrefix(read.Draft.Synthesis, "It stops ["), "]."); got != want {
			t.Errorf("%s became %q, want %q", cited, got, want)
		}
	}
}

// A worker that read a file, changed it and read the cited lines again observed the
// newer lines. A plain link means those, so the answer needs no repair. Two workers'
// copies still compete.
func TestALinkMeansTheLinesLastReadInOneFile(t *testing.T) {
	read := func(ordinal, line int, revision, text string) evidence.Record {
		return evidence.Record{
			Handle: evidence.FormatHandle("read", ordinal), Kind: "read", Shape: evidence.ShapeFileRegion, Path: "src/board.go",
			Body: []string{fmt.Sprintf("%d\t%s", line, text)}, LineRanges: []evidence.LineRange{{Start: line, End: line}},
			SourceDelivery: &evidence.SourceDelivery{ResponseID: "response", DeliveryID: "delivery", Source: toolcontract.SourcePin{SourceID: "copy/src/board.go", Revision: revision}, StartLine: line, EndLine: line, LineNumbered: true},
		}
	}
	older := []evidence.Record{read(1, 270, "r1", "old describe"), read(2, 383, "r1", "old prompt")}
	newer := []evidence.Record{read(3, 270, "r2", "describe the position"), read(4, 383, "r2", "build the prompt")}
	answer := ParseCloseoutDraft("It leads with a briefing [src/board.go:383](src/board.go#L383) from a new method [src/board.go:270](src/board.go#L270).", citationmd.Options{})
	open := func(legs map[string][]evidence.Record) int {
		merged := evidence.InitLedger()
		for leg, records := range legs {
			evidence.MergeLedger(&merged, evidence.NamespaceLedger(evidence.AssembleLedger(records), leg))
		}
		return len(ResolveDraftCitations(evidence.CitationRoots{}, "implement_investigate", answer, CloseoutEvidence{Ledger: merged}, nil).Rejected())
	}
	if n := open(map[string][]evidence.Record{"leg-a": append(slices.Clone(older), newer...)}); n != 0 {
		t.Fatalf("%d links open after the file was read again", n)
	}
	if n := open(map[string][]evidence.Record{"leg-a": older, "leg-b": newer}); n != 2 {
		t.Fatalf("%d links open between two copies, want 2", n)
	}
}

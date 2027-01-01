package guidance

import (
	"fmt"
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

// readOf is one line that a session read from its copy of src/board.go, printed with
// its number or, as sed does, without.
func readOf(session string, ordinal, line int, revision, text string, numbered bool) (string, evidence.Record) {
	if numbered {
		text = fmt.Sprintf("%d\t%s", line, text)
	}
	return session, evidence.Record{
		Handle: evidence.FormatHandle("read", ordinal), Kind: "read", Shape: evidence.ShapeFileRegion, Path: "src/board.go",
		Body: []string{text}, LineRanges: []evidence.LineRange{{Start: line, End: line}},
		SourceDelivery: &evidence.SourceDelivery{ResponseID: "response", DeliveryID: "delivery", Source: toolcontract.SourcePin{SourceID: session + "/src/board.go", Revision: revision}, StartLine: line, EndLine: line, LineNumbered: numbered},
	}
}

// A file can be read before and after a change, and by a worker in its own copy. A
// citation of a line that any of them showed is settled. Its receipt is a reading that
// shows the line, the answering session's own before a worker's, and the last of those.
// Whatever the host offers for
// one that is not settled is settled when it is sent back, so it is never the
// reference the host just refused.
func TestAnObservedLineSettlesAndEveryOfferIsAccepted(t *testing.T) {
	type reading struct {
		session, revision, text string
		ordinal, line           int
		unnumbered              bool
	}
	before, after := reading{"", "r1", "old prompt", 1, 108, false}, reading{"", "r2", "new prompt", 2, 108, false}
	worker, second := reading{"leg-a", "r1", "old prompt", 1, 108, false}, reading{"leg-b", "r3", "third prompt", 1, 108, false}
	counted := reading{"", "r2", "new prompt", 2, 108, true}
	elsewhere := reading{"leg-b", "r3", "describe", 2, 40, false}
	for name, tc := range map[string]struct {
		readings []reading
		receipt  string
	}{
		"before and after a change":      {[]reading{before, after}, "read#2"},
		"a worker's copy beside both":    {[]reading{before, after, worker}, "read#2"},
		"the worker's copies come first": {[]reading{worker, second, before, after}, "read#2"},
		"two workers' copies":            {[]reading{worker, second}, "leg-b:read#1"},
		"the last one without numbers":   {[]reading{before, counted, worker}, "read#2"},
		"another line elsewhere":         {[]reading{after, elsewhere}, "read#2"},
		"the chat read another line":     {[]reading{worker, {"", "r1", "describe", 1, 40, false}}, "leg-a:read#1"},
		"only another line":              {[]reading{elsewhere}, ""},
	} {
		ledger := evidence.InitLedger()
		for _, r := range tc.readings {
			session, rec := readOf(r.session, r.ordinal, r.line, r.revision, r.text, !r.unnumbered)
			evidence.MergeLedger(&ledger, evidence.NamespaceLedger(evidence.AssembleLedger([]evidence.Record{rec}), session))
		}
		judge := func(source string) (DraftCitationResolution, CloseoutDraft) {
			draft := ParseCloseoutDraft(source, citationmd.Options{})
			return ResolveDraftCitations(evidence.CitationRoots{}, "implement_investigate", draft, CloseoutEvidence{Ledger: ledger}, nil), draft
		}
		for _, source := range []string{
			"[src/board.go:108]", "[src/board.go:108](src/board.go#L108)", "[src/board.go:108-108]", "[board.go:108]", "[src/board.go:107-109]", "[src/board.go:40]",
			`[src/board.go:108 "nowhere in it"]`, "[read#1/src/board.go:109]", "[read#9/src/board.go:108]", "[src/board.go:500]",
		} {
			resolved, draft := judge("It starts there " + source + ".")
			if strings.HasPrefix(source, "[src/board.go:108]") || source == "[src/board.go:108-108]" {
				if rejected := len(resolved.Rejected()); (rejected == 0) != (tc.receipt != "") {
					t.Errorf("%s: %s leaves %d references open", name, source, rejected)
				} else if rejected == 0 && resolved.Occurrences[0].Resolution.Handle != tc.receipt {
					t.Errorf("%s: %s rests on %q, want %q", name, source, resolved.Occurrences[0].Resolution.Handle, tc.receipt)
				}
			}
			targets, _ := CloseoutRepairHintData(evidence.CitationRoots{}, draft, resolved, CloseoutEvidence{Ledger: ledger}, nil)["repair_targets"].([]map[string]any)
			for _, target := range targets {
				use, offered := target["use"].(string)
				if !offered {
					continue
				}
				if again, _ := judge("It starts there [" + use + "]."); use == target["token"] || len(again.Occurrences) != 1 || len(again.Rejected()) != 0 {
					t.Errorf("%s: %s was refused and %q offered for it, which is refused too", name, source, use)
				}
			}
		}
	}
}

package guidance

import (
	"fmt"
	"maps"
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

// citedReading is a passage of src/board.go that a session read from its copy, printed
// with line numbers or, as sed does, without.
type citedReading struct {
	session, kind string
	ordinal       int
	revision      string
	line          int
	text          string
	unnumbered    bool
}

func (r citedReading) record(seq int) evidence.Record {
	lines := strings.Split(r.text, "\n")
	end := r.line + len(lines) - 1
	for i := range lines {
		if !r.unnumbered {
			lines[i] = fmt.Sprintf("%d\t%s", r.line+i, lines[i])
		}
	}
	return evidence.Record{
		Handle: evidence.FormatHandle(r.kind, r.ordinal), Kind: r.kind, Shape: evidence.ShapeFileRegion, Path: "src/board.go",
		Body: lines, LineRanges: []evidence.LineRange{{Start: r.line, End: end}}, Custody: evidence.FileCustody{Seq: seq},
		SourceDelivery: &evidence.SourceDelivery{ResponseID: "response", DeliveryID: "delivery", Source: toolcontract.SourcePin{SourceID: r.session + "/src/board.go", Revision: r.revision}, StartLine: r.line, EndLine: end, LineNumbered: !r.unnumbered},
	}
}

// A file can be read before and after a change, and by a worker in its own copy. A
// citation of a line, a range or the whole file that any of them showed is settled.
// Its receipt is a reading that shows the place, the answering session's own before a
// worker's, and the last of those. Whatever the host offers for a citation that is not
// settled is settled when it is sent back, so it is never the reference the host just
// refused.
func TestAnObservedLineSettlesAndEveryOfferIsAccepted(t *testing.T) {
	const rest = "\ntwo\nthree\nfour\nfive\nsix\nseven\nreturn the answer"
	before := citedReading{"", "read", 1, "r1", 108, "old prompt" + rest, false}
	after := citedReading{"", "read", 2, "r2", 108, "new prompt" + rest, false}
	counted := citedReading{"", "read", 2, "r2", 108, "new prompt" + rest, true}
	printed := citedReading{"", "command", 1, "r2", 108, "new prompt" + rest, false}
	worker := citedReading{"leg-a", "read", 1, "r1", 108, "old prompt" + rest, false}
	second := citedReading{"leg-b", "read", 1, "r3", 108, "third prompt" + rest, false}
	start := citedReading{"", "read", 3, "r2", 108, "new prompt\ntwo", false}
	elsewhere := citedReading{"leg-b", "read", 2, "r3", 40, "describe", false}
	own := citedReading{"", "read", 1, "r1", 40, "describe", false}
	for name, tc := range map[string]struct {
		readings          []citedReading
		line, place, file string // receipts of line 108, of 108-115 and of the file
	}{
		"before and after a change":      {[]citedReading{before, after}, "read#2", "read#2", "read#2"},
		"a worker's copy beside both":    {[]citedReading{before, after, worker}, "read#2", "read#2", "read#2"},
		"the worker's copies come first": {[]citedReading{worker, second, before, after}, "read#2", "read#2", "read#2"},
		"two workers' copies":            {[]citedReading{worker, second}, "leg-b:read#1", "leg-b:read#1", "leg-b:read#1"},
		"the last one without numbers":   {[]citedReading{before, counted, worker}, "read#2", "read#2", "read#2"},
		"the last one by another tool":   {[]citedReading{before, printed, worker}, "command#1", "command#1", "command#1"},
		"the last one shows only a part": {[]citedReading{before, after, start, worker}, "read#3", "read#2", "read#3"},
		"another line elsewhere":         {[]citedReading{after, elsewhere}, "read#2", "read#2", "read#2"},
		"the chat read another line":     {[]citedReading{worker, own}, "leg-a:read#1", "leg-a:read#1", "read#1"},
		"only another line, by a worker": {[]citedReading{elsewhere}, "", "", "leg-b:read#2"},
	} {
		ledger := evidence.InitLedger()
		for sessions := tc.readings; len(sessions) > 0; {
			session, records := sessions[0].session, []evidence.Record(nil)
			for len(sessions) > 0 && sessions[0].session == session {
				records, sessions = append(records, sessions[0].record(len(records)+1)), sessions[1:]
			}
			evidence.MergeLedger(&ledger, evidence.NamespaceLedger(evidence.AssembleLedger(records), session))
		}
		receipts := map[string]string{
			"[src/board.go:108]": tc.line, "[src/board.go:108](src/board.go#L108)": tc.line, "[src/board.go:108-108]": tc.line,
			"[src/board.go:108-115]": tc.place, `[src/board.go:108-115 "return the answer"]`: tc.place, "[src/board.go]": tc.file,
		}
		judge := func(source string) (DraftCitationResolution, CloseoutDraft) {
			draft := ParseCloseoutDraft(source, DraftParseOptions(evidence.CitationRoots{}, ledger))
			return ResolveDraftCitations(evidence.CitationRoots{}, "implement_investigate", draft, CloseoutEvidence{Ledger: ledger}, nil), draft
		}
		for _, source := range append(slices.Sorted(maps.Keys(receipts)),
			"[board.go:108]", "[src/board.go:107-116]", "[src/board.go:40]", `[src/board.go:108 "nowhere in it"]`,
			"[read#1/src/board.go:109]", "[read#9/src/board.go:108]", "[src/board.go:500]",
		) {
			resolved, draft := judge("It starts there " + source + ".")
			if receipt, named := receipts[source]; named {
				if rejected := len(resolved.Rejected()); (rejected == 0) != (receipt != "") {
					t.Errorf("%s: %s leaves %d references open", name, source, rejected)
				} else if rejected == 0 && resolved.Occurrences[0].Resolution.Handle != receipt {
					t.Errorf("%s: %s rests on %q, want %q", name, source, resolved.Occurrences[0].Resolution.Handle, receipt)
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

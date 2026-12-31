package guidance

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvaluateFindingSummaryRefusesZeroAndOverflowLineNumbers(t *testing.T) {
	ev := evidence.InitLedger()
	ev.Handles["read#1"] = evidence.Record{
		Handle:     "read#1",
		Kind:       "read",
		Shape:      evidence.ShapeFileRegion,
		Path:       "pkg/app.go",
		LineRanges: []evidence.LineRange{{Start: 1, End: 5}},
		Body: []string{
			"1|package app",
			"2|func Run() {}",
			"3|func Stop() {}",
		},
	}
	ev.ByPath["pkg/app.go"] = []string{"read#1"}

	// Valid positive line passes.
	if res := EvaluateFindingSummary(evidence.CitationRoots{}, "Run exists", "read#1:2", ev); !res.Grounded {
		t.Fatalf("valid read#1:2 unexpectedly refused: %+v", res)
	}

	// Zero and overflowing line numbers must be refused rather than silently dropped.
	for _, ref := range []string{"read#1:0", "read#1:99999999999999999999"} {
		res := EvaluateFindingSummary(evidence.CitationRoots{}, "bad line ref", ref, ev)
		if res.Grounded || res.Code != policycode.FindingUngrounded {
			t.Fatalf("ref %q should be refused as ungrounded, got %+v", ref, res)
		}
	}
}

func TestBindLooseCitationRequiresLineMatchOrUniqueReanchor(t *testing.T) {
	t.Run("unique quote on another line corrects and records line", func(t *testing.T) {
		ev := evidence.InitLedger()
		ev.Handles["read#1"] = evidence.Record{
			Handle:     "read#1",
			Kind:       "file_region",
			Path:       "pkg/service.go",
			LineRanges: []evidence.LineRange{{Start: 1, End: 12}},
			Body: []string{
				"1: package service",
				"2: // header",
				"10: return errUniqueQuoteMismatch",
			},
		}
		ev.ByPath["pkg/service.go"] = []string{"read#1"}

		finding := WorkerFindingInput{
			Path:     "pkg/service.go",
			Line:     1,
			Excerpt:  "return errUniqueQuoteMismatch",
			Evidence: "read#99",
		}
		res := bindLooseCitation(evidence.CitationRoots{}, finding, ev, evidence.Resolution{
			Path:    "pkg/service.go",
			Line:    1,
			Verdict: evidence.VerdictUnverifiable,
		})
		if res.Verdict != evidence.VerdictBound {
			t.Fatalf("expected VerdictBound via re-anchor, got %+v", res)
		}
		if res.Handle != "read#1" || res.Line != 10 || res.LineCorrectedFrom != 1 {
			t.Fatalf("expected handle=read#1 line=10 corrected_from=1, got %+v", res)
		}
	})

	t.Run("duplicate quote in same read is not accepted with wrong line", func(t *testing.T) {
		ev := evidence.InitLedger()
		ev.Handles["read#1"] = evidence.Record{
			Handle:     "read#1",
			Kind:       "file_region",
			Path:       "pkg/service.go",
			LineRanges: []evidence.LineRange{{Start: 1, End: 12}},
			Body: []string{
				"1: package service",
				"5: return errRepeatedQuoteHere",
				"10: return errRepeatedQuoteHere",
			},
		}
		ev.ByPath["pkg/service.go"] = []string{"read#1"}

		finding := WorkerFindingInput{
			Path:     "pkg/service.go",
			Line:     1,
			Excerpt:  "return errRepeatedQuoteHere",
			Evidence: "read#99",
		}
		res := bindLooseCitation(evidence.CitationRoots{}, finding, ev, evidence.Resolution{
			Path:    "pkg/service.go",
			Line:    1,
			Verdict: evidence.VerdictUnverifiable,
		})
		if res.Verdict == evidence.VerdictBound || res.Verdict == evidence.VerdictMatched {
			t.Fatalf("duplicate quote on wrong line must not bind as grounded: %+v", res)
		}
		if res.Verdict != evidence.VerdictAmbiguous {
			t.Fatalf("duplicate quote in single record = %q, want %q", res.Verdict, evidence.VerdictAmbiguous)
		}
	})

	t.Run("duplicate quote in one record plus single match in another is ambiguous", func(t *testing.T) {
		ev := evidence.InitLedger()
		ev.Handles["read#1"] = evidence.Record{
			Handle:     "read#1",
			Kind:       "file_region",
			Path:       "pkg/service.go",
			LineRanges: []evidence.LineRange{{Start: 1, End: 12}},
			Body: []string{
				"1: package service",
				"5: return errRepeatedAcrossHandles",
				"10: return errRepeatedAcrossHandles",
			},
		}
		ev.Handles["read#2"] = evidence.Record{
			Handle:     "read#2",
			Kind:       "file_region",
			Path:       "pkg/service.go",
			LineRanges: []evidence.LineRange{{Start: 20, End: 30}},
			Body: []string{
				"20: func other() error {",
				"25: return errRepeatedAcrossHandles",
			},
		}
		ev.ByPath["pkg/service.go"] = []string{"read#1", "read#2"}

		finding := WorkerFindingInput{
			Path:     "pkg/service.go",
			Line:     1,
			Excerpt:  "return errRepeatedAcrossHandles",
			Evidence: "read#99",
		}
		res := bindLooseCitation(evidence.CitationRoots{}, finding, ev, evidence.Resolution{
			Path:    "pkg/service.go",
			Line:    1,
			Verdict: evidence.VerdictUnverifiable,
		})
		if res.Verdict != evidence.VerdictAmbiguous {
			t.Fatalf("ambiguous quote across records = %+v, want VerdictAmbiguous", res)
		}
	})
}

func TestProseLeaksCompareWholePathLineReferencesAcrossWholeText(t *testing.T) {
	ev := evidence.InitLedger()
	ev.Handles["read#1"] = evidence.Record{
		Handle:     "read#1",
		Kind:       "file_region",
		Path:       "f.go",
		LineRanges: []evidence.LineRange{{Start: 42, End: 42}},
		Body:       []string{"42: func target() {}"},
	}
	ev.ByPath["f.go"] = []string{"read#1"}
	ev.Handles["read#2"] = evidence.Record{
		Handle: "read#2",
		Kind:   "read",
		Path:   "pkg/app.go",
		Body:   []string{"package app"},
	}
	ev.ByPath["pkg/app.go"] = []string{"read#2"}

	hasLeak := func(leaks []Leak, kind, token string) bool {
		for _, leak := range leaks {
			if leak.Kind == kind && leak.Token == token {
				return true
			}
		}
		return false
	}

	// f.go:42 must not match inside f.go:420.
	if leaks := ProseLeaks("See f.go:420 for details.", ev, TypedChannel{}); hasLeak(leaks, leakKindPathLine, "f.go:42") {
		t.Fatalf("f.go:42 falsely matched inside f.go:420: %+v", leaks)
	}

	// Sentence-ending period and line-range hyphen end a path:line reference.
	for _, narrative := range []string{
		"See f.go:42.",
		"f.go:42-50",
		"Compare f.go:420 with f.go:42 in the trace.",
	} {
		if leaks := ProseLeaks(narrative, ev, TypedChannel{}); !hasLeak(leaks, leakKindPathLine, "f.go:42") {
			t.Fatalf("expected path:line leak f.go:42 in %q, got %+v", narrative, leaks)
		}
	}

	// Sentence-ending period ends a plain path reference, while an extended suffix does not.
	for _, narrative := range []string{"See pkg/app.go.", "See pkg/app.go. Next line."} {
		if leaks := ProseLeaks(narrative, ev, TypedChannel{}); !hasLeak(leaks, evidence.ObservedCitationKindBacktickPath, "pkg/app.go") {
			t.Fatalf("expected plain path leak pkg/app.go in %q, got %+v", narrative, leaks)
		}
	}
	if leaks := ProseLeaks("See pkg/app.go.bak for backup.", ev, TypedChannel{}); hasLeak(leaks, evidence.ObservedCitationKindBacktickPath, "pkg/app.go") {
		t.Fatalf("pkg/app.go falsely matched inside pkg/app.go.bak: %+v", leaks)
	}
}

func TestFormatOffenderReportRespectsTwoByteSeparatorLimit(t *testing.T) {
	// Six 40-byte tokens + five 2-byte ", " separators = 250 bytes (> 240),
	// whereas counting ", " as 1 byte would total 245 (still over) — use eight
	// 29-byte tokens: 8*29 = 232, + 7*1 = 239 (fits old bug), + 7*2 = 246 (> 240)!
	tok := strings.Repeat("a", 29)
	tokens := make([]string, 8)
	for i := range tokens {
		tokens[i] = tok
	}
	report := FormatOffenderReport(tokens)
	if len(report.Sample) > MaxOffenderSampleChars {
		t.Fatalf("Sample length = %d exceeds MaxOffenderSampleChars (%d): %q", len(report.Sample), MaxOffenderSampleChars, report.Sample)
	}
	if report.Omitted == 0 {
		t.Fatalf("expected at least one omitted token to stay within %d bytes, got %+v", MaxOffenderSampleChars, report)
	}
}

// A quote is found in the record of its file in whichever attached folder the file is.
func TestLooseCitationBindsInAnAttachedFolder(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	roots := evidence.CitationRoots{ActiveRootID: "first", ProjectDir: first, Roots: []projectroot.RootRef{
		{ID: "first", Label: "first", Path: first, IsPrimary: true}, {ID: "second", Label: "second", Path: second},
	}}
	window, err := evidence.ConfirmNumberedWindow("guide.md", "1\t# guide\n2\tthe limit is forty requests\n3\t", "resp", "deliv")
	testutil.FailErr(t, "ConfirmNumberedWindow", err)
	guide := window.Record()
	guide.Handle, guide.RootID = "read#1", "second"
	evidence.StampDisplayKeys(roots, &guide)
	finding := WorkerFindingInput{Path: filepath.Join(second, "guide.md"), Line: 2, Excerpt: "the limit is forty requests", Evidence: "read#99"}
	res := bindLooseCitation(roots, finding, evidence.AssembleLedger([]evidence.Record{guide}), evidence.Resolution{Verdict: evidence.VerdictUnverifiable})
	if res.Verdict != evidence.VerdictBound || res.Handle != "read#1" {
		t.Fatalf("resolution = %+v, want the record of the attached folder", res)
	}
}

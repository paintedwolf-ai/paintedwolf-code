package guidance

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/policycode"
)

func sourceObservation(handle, path string, line int, text string) evidence.Record {
	return evidence.Record{Handle: handle, Kind: "read", Shape: evidence.ShapeFileRegion,
		Path: path, LineRanges: []evidence.LineRange{{Start: line, End: line}},
		Body: []string{hostmarker.FormatNumberedLines([]string{text}, line)}}
}

func TestQuotedPlaceIsCreditedToTheReadingThatHoldsIt(t *testing.T) {
	const path = "fixture.go"
	const excerpt = "return &tls.Config{InsecureSkipVerify: true}"
	wrong := []evidence.Record{
		{Handle: "scan#2", Kind: "scan", Shape: evidence.ShapeArtifact},
		sourceObservation("read#1", "auth.go", 7, excerpt),
		sourceObservation("read#1", path, 90, "return nil"),
	}
	for _, rec := range wrong {
		for name, tc := range map[string]struct {
			finding WorkerFindingInput
			want    string
		}{
			"exact place":       {WorkerFindingInput{Path: path, Line: 7, Excerpt: excerpt}, "read#9"},
			"exact range":       {WorkerFindingInput{Path: path, Line: 7, EndLine: 7, Excerpt: excerpt}, "read#9"},
			"other line":        {WorkerFindingInput{Path: path, Line: 8, Excerpt: excerpt}, ""},
			"altered quotation": {WorkerFindingInput{Path: path, Line: 7, Excerpt: "return &tls.Config{InsecureSkipVerify: false}"}, ""},
			"unread path":       {WorkerFindingInput{Path: "other.go", Line: 7, Excerpt: excerpt}, ""},
		} {
			t.Run(rec.Handle+"/"+rec.Path+"/"+name, func(t *testing.T) {
				ev := evidence.AssembleLedger([]evidence.Record{rec, sourceObservation("read#9", path, 7, excerpt)})
				tc.finding.Evidence = rec.Handle
				eval := EvaluateWorkerCitations(evidence.CitationRoots{}, []WorkerFindingInput{tc.finding}, nil, WorkerNarrativeInput{}, ev)
				if tc.want == "" {
					if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
						t.Fatalf("accepted without an exact match: %+v", eval)
					}
					return
				}
				if eval.Code != "" || eval.Resolutions[0].Handle != tc.want || eval.BindAdvisoryCount != 1 {
					t.Fatalf("eval = %+v, want %s", eval, tc.want)
				}
			})
		}
	}
}

// Two readings of a file that changed between them show the same text on
// different lines. A quoted place belongs to the one that showed it there.
func TestAQuotedPlaceIsNotCreditedToAReadingThatShowedItElsewhere(t *testing.T) {
	const path = "fixture.go"
	const excerpt = "return &tls.Config{InsecureSkipVerify: true}"
	reading := func(handle string, lines ...string) evidence.Record {
		rec := sourceObservation(handle, path, 6, strings.Join(lines, "\n"))
		rec.LineRanges = []evidence.LineRange{{Start: 6, End: 5 + len(lines)}}
		rec.Body = []string{hostmarker.FormatNumberedLines(lines, 6)}
		return rec
	}
	before := reading("read#1", "func config() {", excerpt, "}", "// end")
	after := reading("read#2", "func config() {", "// unsafe", excerpt, "}")
	other := sourceObservation("read#3", "auth.go", 1, "package auth")
	for _, order := range [][]evidence.Record{{before, after, other}, {after, before, other}} {
		for _, cited := range []string{"", "read#3"} {
			for _, tc := range []struct {
				line, end int
				want      string
			}{{7, 0, "read#1"}, {8, 0, "read#2"}, {7, 7, "read#1"}, {8, 9, "read#2"}} {
				finding := WorkerFindingInput{Path: path, Line: tc.line, EndLine: tc.end, Excerpt: excerpt, Evidence: cited}
				eval := EvaluateWorkerCitations(evidence.CitationRoots{}, []WorkerFindingInput{finding}, nil, WorkerNarrativeInput{}, evidence.AssembleLedger(order))
				if eval.Code != "" || eval.Resolutions[0].Handle != tc.want || eval.Resolutions[0].Line != tc.line {
					t.Errorf("%s first, cited %q at %d-%d: %+v, want %s", order[0].Handle, cited, tc.line, tc.end, eval, tc.want)
				}
			}
		}
	}
}

// A worker that gets every wrong citation at once can correct them in one go.
func TestEveryRefusedCitationIsNamedWithWhatWasObserved(t *testing.T) {
	ev := evidence.AssembleLedger([]evidence.Record{
		sourceObservation("read#1", "a.go", 7, "return err"),
		sourceObservation("read#2", "b.go", 1, "package b"),
		{Handle: "scan#3", Kind: "scan", Shape: evidence.ShapeArtifact},
	})
	findings := []WorkerFindingInput{{Path: "a.go", Line: 7, Excerpt: "return err", Evidence: "read#1"}}
	findings = append(findings,
		WorkerFindingInput{Path: "a.go", Line: 7, Excerpt: "return nil, nil", Evidence: "read#1"},
		WorkerFindingInput{Path: "b.go", Line: 40, Excerpt: "func Missing() error", Evidence: "read#2"},
		WorkerFindingInput{Path: "https://example.com/guide", Line: 1, Excerpt: "Install it", Evidence: "scan#3"},
	)
	for i := range 20 {
		findings = append(findings, WorkerFindingInput{Path: fmt.Sprintf("unread%d.go", i), Line: 1, Excerpt: "package unread", Evidence: "read#1"})
	}
	eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
	faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
	named := 0
	for _, citations := range faults {
		named += len(citations)
	}
	if named != len(findings)-1 {
		t.Fatalf("%d of %d refused citations named: %v", named, len(findings)-1, faults)
	}
	for fact, want := range map[string][]string{
		CitationsOtherText:   {`read#1 a.go:7 ("return nil, nil") (read#1: "return err"; quote not shown in this file)`},
		CitationsOtherLines:  {`read#2 b.go:40 ("func Missing() error") (read#2: 1-1; quote not shown in this file)`},
		CitationsWithoutFile: {"scan#3"},
	} {
		if !slices.Equal(faults[fact], want) {
			t.Errorf("%s is %v, want %v", fact, faults[fact], want)
		}
	}
	if got := faults[CitationsOtherFile]; len(got) != 20 || !strings.HasSuffix(got[0], "(read#1: a.go)") {
		t.Errorf("%s is %v", CitationsOtherFile, got)
	}
}

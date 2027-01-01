package guidance

import (
	"fmt"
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

// A worker that gets every wrong citation at once can correct them in one go.
func TestEveryRefusedCitationIsNamedWithWhatWasObserved(t *testing.T) {
	ev := evidence.AssembleLedger([]evidence.Record{
		sourceObservation("read#1", "a.go", 7, "return err"),
		sourceObservation("read#2", "b.go", 1, "package b"),
		{Handle: "scan#3", Kind: "scan", Shape: evidence.ShapeArtifact},
	})
	findings := []WorkerFindingInput{{Path: "a.go", Line: 7, Excerpt: "return err", Evidence: "read#1"}}
	want := []string{"read#1 shows line 7 as \"return err\"", "read#2 lines 1-1", "nothing observed in this round"}
	findings = append(findings,
		WorkerFindingInput{Path: "a.go", Line: 7, Excerpt: "return nil, nil", Evidence: "read#1"},
		WorkerFindingInput{Path: "b.go", Line: 40, Excerpt: "func Missing() error", Evidence: "read#2"},
	)
	for i := range 20 {
		findings = append(findings, WorkerFindingInput{Path: fmt.Sprintf("unread%d.go", i), Line: 1, Excerpt: "package unread", Evidence: "read#1"})
	}
	eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
	lines := strings.Split(CitationFaults(evidence.CitationRoots{}, findings, eval, ev), "\n")
	if len(lines) != len(findings)-1 {
		t.Fatalf("%d of %d refused citations named:\n%s", len(lines), len(findings)-1, strings.Join(lines, "\n"))
	}
	for i, part := range want[:2] {
		if !strings.Contains(lines[i], part) {
			t.Errorf("line %q lacks %q", lines[i], part)
		}
	}
}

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

func TestCitationRepairDoesNotGuessSourceEvidence(t *testing.T) {
	const excerpt = "return &tls.Config{InsecureSkipVerify: true}"
	res := evidence.Resolution{Handle: "scan#2", Path: "fixture.go", Line: 7, Excerpt: excerpt, Verdict: evidence.VerdictUnverifiable}
	for name, records := range map[string][]evidence.Record{
		"missing":       nil,
		"wrong path":    {sourceObservation("read#9", "other.go", 7, excerpt)},
		"wrong excerpt": {sourceObservation("read#9", "fixture.go", 7, "return nil")},
		"outside range": {sourceObservation("read#9", "fixture.go", 100, excerpt)},
		"ambiguous":     {sourceObservation("read#9", "fixture.go", 7, excerpt), sourceObservation("read#10", "fixture.go", 7, excerpt)},
		"survey":        {{Handle: "survey#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "fixture.go", Survey: true, Body: []string{excerpt}}},
	} {
		t.Run(name, func(t *testing.T) {
			records = append(records, evidence.Record{Handle: "scan#2", Kind: "scan", Shape: evidence.ShapeArtifact})
			got := CitedHandleRanges([]evidence.Resolution{res}, evidence.AssembleLedger(records))
			if got != "scan#2 shape artifact" {
				t.Fatalf("guessed source repair: %q", got)
			}
		})
	}
}

func TestCitationRepairBoundsAndDeduplicatesFeedback(t *testing.T) {
	var records []evidence.Record
	var resolutions []evidence.Resolution
	for i := range 10 {
		handle := fmt.Sprintf("read#%d", i+1)
		records = append(records, sourceObservation(handle, "f.go", i+1, "return nil"))
		res := evidence.Resolution{Handle: handle, Verdict: evidence.VerdictUnverifiable}
		resolutions = append(resolutions, res, res)
	}
	resolutions = append(resolutions, evidence.Resolution{Handle: "read#1", Verdict: evidence.VerdictMatched})
	got := CitedHandleRanges(resolutions, evidence.AssembleLedger(records))
	if strings.Count(got, "; ") != citedHandleRangeLimit-1 || strings.Contains(got, "read#9 ") {
		t.Fatalf("unbounded feedback: %q", got)
	}
	if got := CitedHandleRanges([]evidence.Resolution{{Verdict: evidence.VerdictUnverifiable}}, evidence.Ledger{}); got != "" {
		t.Fatalf("invented observation: %q", got)
	}
}

func TestCitationRepairSuggestsOnlyCurrentLedgerSource(t *testing.T) {
	const excerpt = "return &tls.Config{InsecureSkipVerify: true}"
	res := evidence.Resolution{Handle: "read#old", Path: "fixture.go", Line: 7, Excerpt: excerpt, Verdict: evidence.VerdictUnverifiable}
	current := evidence.AssembleLedger([]evidence.Record{sourceObservation("read#9", "fixture.go", 7, excerpt)})
	got := CitedHandleRanges([]evidence.Resolution{res}, current)
	if got != "fixture.go:7 excerpt matches read#9; use that handle in evidence for this source citation" {
		t.Fatalf("repair = %q", got)
	}
	if got := CitedHandleRanges([]evidence.Resolution{res}, evidence.Ledger{}); got != "" {
		t.Fatalf("suggested absent prior-job evidence: %q", got)
	}
}

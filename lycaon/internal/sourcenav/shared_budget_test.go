package sourcenav_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestPrepareRejectsStaleOrMismatchedParsedUnits(t *testing.T) {
	t.Parallel()

	src := []byte("package sample\n\nfunc RealSymbol() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n")
	bogus := []guidance.SourceNavStructuralUnit{
		{Kind: "function", Name: "MismatchedSentinel", NameLine: 3, FirstLine: 3, LastLine: 7, Named: true},
	}

	cases := []struct {
		name   string
		parsed *guidance.SourceNavParsedUnits
	}{
		{
			name:   "mismatched root",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r-other", ViewID: "primary", Path: "sample.go", Revision: "rev-1", Units: bogus},
		},
		{
			name:   "mismatched view",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r1", ViewID: "overlay-2", Path: "sample.go", Revision: "rev-1", Units: bogus},
		},
		{
			name:   "mismatched path",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r1", ViewID: "primary", Path: "other.go", Revision: "rev-1", Units: bogus},
		},
		{
			name:   "stale revision",
			parsed: &guidance.SourceNavParsedUnits{RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-stale", Units: bogus},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := sourcenav.NewService(nil)
			svc.BeginTurn("s-mismatch", "t1")
			cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
				EnabledPolicies: everyPolicy,
				SessionID:       "s-mismatch",
				TurnID:          "t1",
				CallerID:        "coordinator",
				Observation: guidance.SourceNavObservation{
					InvocationID: "inv-mismatch",
					Reads: []guidance.SourceNavReadWindow{{
						RootID:      "r1",
						ViewID:      "primary",
						Path:        "sample.go",
						Revision:    "rev-1",
						FirstLine:   3,
						LastLine:    4,
						SourceBytes: src,
						ParsedUnits: tc.parsed,
					}},
				},
			})
			if ok && cand.HasNote() && strings.Contains(cand.Note.Summary, "MismatchedSentinel") {
				t.Fatalf("mismatched ParsedUnits (%s) was reused: %q", tc.name, cand.Note.Summary)
			}
		})
	}
}

func TestPrepareReusesNoUnitParsedResultWithoutReparsing(t *testing.T) {
	t.Parallel()

	svc := sourcenav.NewService(nil)
	svc.BeginTurn("s-empty-units", "t1")
	// SourceBytes contains a function that would emit a note if reparsed, but
	// matching ParsedUnits explicitly records a completed parse with zero units.
	src := []byte("package sample\n\nfunc WouldEmitIfReparsed() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n")
	emptyParsed := &guidance.SourceNavParsedUnits{
		RootID:   "r1",
		ViewID:   "primary",
		Path:     "sample.go",
		Revision: "rev-empty",
		Units:    nil,
	}

	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-empty-units",
		TurnID:          "t1",
		CallerID:        "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-empty-units",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "primary",
				Path:        "sample.go",
				Revision:    "rev-empty",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: src,
				ParsedUnits: emptyParsed,
			}},
		},
	})
	if !ok {
		t.Fatalf("expected ok=true for delivered line settlement")
	}
	if cand.HasNote() {
		t.Fatalf("expected no note when matching empty ParsedUnits is reused, got %+v", cand.Note)
	}
}

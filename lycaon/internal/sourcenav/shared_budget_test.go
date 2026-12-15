package sourcenav_test

import (
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestPrepareReusesAuthorizedParseAcrossInterveningSettlementDelay(t *testing.T) {
	t.Parallel()

	svc := sourcenav.NewService(nil, nil, nil)
	src := []byte("package sample\n\nfunc Target() int {\n\treturn 42\n}\n")
	parsed := &guidance.SourceNavParsedUnits{
		RootID:   "r1",
		ViewID:   "primary",
		Path:     "sample.go",
		Revision: "rev-1",
		Units: []guidance.SourceNavStructuralUnit{
			{Kind: "function", Name: "Target", NameLine: 3, FirstLine: 3, LastLine: 5, Named: true},
		},
	}

	// Capture completed within 10ms of optional work, then intervening ordinary
	// tool/settlement time elapsed past CaptureDeadline. Because CaptureWorkElapsed
	// is still under the 25ms foreground budget and the authorized parse succeeded,
	// Prepare must reuse ParsedUnits and still deliver SOURCE_READ_CONTEXT.
	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s-reuse",
		TurnID:    "t1",
		CallerID:  "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID:       "inv-1",
			TurnID:             "t1",
			CallerID:           "coordinator",
			CaptureDeadline:    time.Now().Add(-50 * time.Millisecond),
			CaptureWorkElapsed: 10 * time.Millisecond,
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "primary",
				Path:        "sample.go",
				Revision:    "rev-1",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: src,
				ParsedUnits: parsed,
			}},
		},
	})
	if !ok || !cand.HasNote() {
		t.Fatalf("expected reused parse note, got ok=%v cand=%+v", ok, cand)
	}
	if cand.Note.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("policy = %q, want %q", cand.Note.Policy, sourcenav.PolicyReadContext)
	}
	if !strings.Contains(cand.Note.Summary, "Target") {
		t.Fatalf("summary %q missing Target", cand.Note.Summary)
	}
	svc.Settle(cand, true, true)
}

func TestPrepareExhaustedBudgetAndExpiredDeadlineDoNotRetryAndPreserveSettlement(t *testing.T) {
	t.Parallel()

	src := []byte("package sample\n\nfunc Alpha() int {\n\tx := 1\n\treturn x\n}\n")

	cases := []struct {
		name string
		obs  guidance.SourceNavObservation
	}{
		{
			name: "exhausted optional work",
			obs: guidance.SourceNavObservation{
				InvocationID:       "inv-exhausted",
				CaptureWorkElapsed: sourcenav.DefaultForegroundBudget,
				Reads: []guidance.SourceNavReadWindow{{
					RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-1",
					FirstLine: 3, LastLine: 4, SourceBytes: src,
				}},
			},
		},
		{
			name: "expired capture deadline",
			obs: guidance.SourceNavObservation{
				InvocationID:    "inv-expired",
				CaptureDeadline: time.Now().Add(-5 * time.Millisecond),
				Reads: []guidance.SourceNavReadWindow{{
					RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-1",
					FirstLine: 3, LastLine: 4, SourceBytes: src,
				}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := sourcenav.NewService(nil, nil, nil)
			cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
				SessionID:   "s-exp",
				TurnID:      "t1",
				CallerID:    "coordinator",
				Observation: tc.obs,
			})
			if !ok {
				t.Fatalf("expected ok=true to preserve delivered line settlement")
			}
			if cand.HasNote() {
				t.Fatalf("expected no note when budget exhausted/expired, got %+v", cand.Note)
			}
			svc.Settle(cand, true, false)

			// Reading the remaining line of Alpha in the same turn must see lines 3-4
			// as already delivered, so the union now covers 3-6 and suppresses the note.
			followUp, ok2 := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
				SessionID: "s-exp",
				TurnID:    "t1",
				CallerID:  "coordinator",
				Observation: guidance.SourceNavObservation{
					InvocationID: "inv-follow",
					Reads: []guidance.SourceNavReadWindow{{
						RootID: "r1", ViewID: "primary", Path: "sample.go", Revision: "rev-1",
						FirstLine: 5, LastLine: 6, SourceBytes: src,
					}},
				},
			})
			if ok2 && followUp.HasNote() {
				t.Fatalf("expected follow-up note suppressed by settled prior lines, got %+v", followUp.Note)
			}
		})
	}
}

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

			svc := sourcenav.NewService(nil, nil, nil)
			cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
				SessionID: "s-mismatch",
				TurnID:    "t1",
				CallerID:  "coordinator",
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

	svc := sourcenav.NewService(nil, nil, nil)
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
		SessionID: "s-empty-units",
		TurnID:    "t1",
		CallerID:  "coordinator",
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

func TestPrepareDeliversPreparsedReadContextWhenAreaOvershootsBudget(t *testing.T) {
	t.Parallel()

	svc := sourcenav.NewService(nil, nil, nil)
	src := []byte("package sample\n\nfunc Target() int {\n\tx := 1\n\ty := 2\n\treturn x + y\n}\n")
	parsed := &guidance.SourceNavParsedUnits{
		RootID:   "r1",
		ViewID:   "primary",
		Path:     "sample.go",
		Revision: "rev-1",
		Units: []guidance.SourceNavStructuralUnit{
			{Kind: "function", Name: "Target", NameLine: 3, FirstLine: 3, LastLine: 7, Named: true},
		},
	}

	// CaptureWorkElapsed reached 26ms because lower-priority area work overshot
	// after Phase 1 already produced an authorized ParsedUnits. Prepare must still
	// emit SOURCE_READ_CONTEXT from ParsedUnits without starting any new parsing.
	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s-preparsed-overshoot",
		TurnID:    "t1",
		CallerID:  "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID:       "inv-overshoot",
			CaptureWorkElapsed: sourcenav.DefaultForegroundBudget + time.Millisecond,
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "primary",
				Path:        "sample.go",
				Revision:    "rev-1",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: src,
				ParsedUnits: parsed,
			}},
		},
	})
	if !ok || !cand.HasNote() || cand.Note.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("expected SOURCE_READ_CONTEXT from preparsed units, got ok=%v cand=%+v", ok, cand)
	}
	svc.Settle(cand, true, true)
}

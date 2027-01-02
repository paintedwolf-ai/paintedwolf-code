package prompts_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPlatformReviewAddendaMatchesStockReviewers(t *testing.T) {
	m := loadTestPlaybookMatcher(t)
	fallback, err := m.MatchPlaybook(nil, "pipeline", "review")
	testutil.FailErr(t, "MatchPlaybook fallback", err)
	if len(fallback) == 0 {
		t.Fatal("expected fallback checklist items")
	}

	for _, agent := range []string{"code-reviewer", "skeptic"} {
		t.Run(agent, func(t *testing.T) {
			for _, phase := range []string{"review", "review_test"} {
				got, err := m.MatchForAgent(agent, "pipeline", phase)
				testutil.FailErr(t, "MatchForAgent "+phase, err)
				want, err := m.MatchPlaybook([]string{"review-addenda"}, "pipeline", phase)
				testutil.FailErr(t, "MatchPlaybook review-addenda "+phase, err)
				if !slices.Equal(got, want) {
					t.Fatalf("%s in phase %q = %v, want review-addenda (%v)", agent, phase, got, want)
				}
				if slices.Equal(got, fallback) {
					t.Fatalf("%s in phase %q matched only fallback (%v)", agent, phase, fallback)
				}
				planReview, err := m.MatchPlaybook([]string{"plan-review-addenda"}, "pipeline", phase)
				testutil.FailErr(t, "MatchPlaybook plan-review-addenda "+phase, err)
				if slices.Equal(got, planReview) {
					t.Fatalf("%s in phase %q was indistinguishable from plan-review-addenda", agent, phase)
				}
			}

			// Nonmatching phase control stays at fallback only.
			unmatched, err := m.MatchForAgent(agent, "pipeline", "implement")
			testutil.FailErr(t, "MatchForAgent implement", err)
			if !slices.Equal(unmatched, fallback) {
				t.Fatalf("%s in unrelated phase implement = %v, want fallback %v", agent, unmatched, fallback)
			}
		})
	}

	// Nonmatching agent control in a review phase must not receive review-addenda.
	nonReviewer, err := m.MatchForAgent("implementer", "pipeline", "review")
	testutil.FailErr(t, "MatchForAgent implementer review", err)
	if !slices.Equal(nonReviewer, fallback) {
		t.Fatalf("implementer in review phase = %v, want fallback %v", nonReviewer, fallback)
	}
}

func TestPlatformVerifyAddendaMatchesDeclaredPhasesOnly(t *testing.T) {
	m := loadTestPlaybookMatcher(t)
	fallback, err := m.MatchPlaybook(nil, "pipeline", "closeout")
	testutil.FailErr(t, "MatchPlaybook fallback", err)
	if len(fallback) == 0 {
		t.Fatal("expected fallback checklist items")
	}

	for _, phase := range []string{"review_test", "closeout"} {
		got, err := m.MatchPlaybook([]string{"verify-addenda"}, "pipeline", phase)
		testutil.FailErr(t, "MatchPlaybook verify-addenda "+phase, err)
		if slices.Equal(got, fallback) {
			t.Fatalf("verify-addenda in phase %q matched only fallback (%v)", phase, fallback)
		}
		review, err := m.MatchPlaybook([]string{"review-addenda"}, "pipeline", phase)
		testutil.FailErr(t, "MatchPlaybook review-addenda "+phase, err)
		if slices.Equal(got, review) {
			t.Fatalf("verify-addenda in phase %q was indistinguishable from review-addenda", phase)
		}
	}

	unmatched, err := m.MatchPlaybook([]string{"verify-addenda"}, "pipeline", "implement")
	testutil.FailErr(t, "MatchPlaybook verify-addenda implement", err)
	if !slices.Equal(unmatched, fallback) {
		t.Fatalf("verify-addenda in unrelated phase implement = %v, want fallback %v", unmatched, fallback)
	}
}

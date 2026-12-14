package webresearch

import (
	"math"
	"testing"
)

// For every declared candidate source, ranking and verification follow its
// declared traits rather than its name.
func TestCandidateSourcesFollowDeclaredTraits(t *testing.T) {
	scorer := newQueryScorer("widget frobnicator calibration", nil, false, CurrentPeriod())
	base := indexCandidate{URL: "https://example.com/guides/widget", Title: "Widget frobnicator calibration", Notes: "calibration guide"}
	baseline := scorer.rankCandidate(base)
	unrelatedPage := pageProbe{live: true, title: "Cooking", textSample: "recipes for soup and bread"}
	for source, traits := range candidateSources {
		c := base
		c.Source = source
		bonus := scorer.rankCandidate(c) - baseline
		if want := map[bool]float64{true: seedRankBonus, false: 0}[traits.seeded]; math.Abs(bonus-want) > 1e-9 {
			t.Errorf("%s: rank bonus %v, want %v", source, bonus, want)
		}
		// Matching title and notes count as evidence only for sources the
		// model did not name.
		if got := probeRelevant(unrelatedPage, c, scorer); got == traits.modelProposed {
			t.Errorf("%s: relevant on metadata = %t, model proposed = %t", source, got, traits.modelProposed)
		}
		// Only remembered sources lose the pass for a page with no text.
		emptyPage := pageProbe{live: true}
		bare := indexCandidate{URL: "https://example.com/x", Source: source}
		if got := probeRelevant(emptyPage, bare, scorer); got == traits.remembered {
			t.Errorf("%s: inconclusive page passes = %t, remembered = %t", source, got, traits.remembered)
		}
	}
	if (candidateSource("undeclared").traits() != candidateSourceTraits{}) {
		t.Error("an undeclared source must earn no traits")
	}
}

package secretmatch

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

// Detector hits arrive in map order, so the reported findings must not depend
// on the order of the raw hits for any catalog example or negative.
func TestDedupeAndSortIsIndependentOfHitOrder(t *testing.T) {
	m := loadBundled(t)
	tried := 0
	for _, text := range catalogScreeningCorpus(t) {
		raw := m.screenLabeledRaw(t.Context(), "", text)
		if len(raw) < 2 {
			continue
		}
		tried++
		want := DedupeAndSort(slices.Clone(raw))
		for i, perm := range hitPermutations(raw) {
			if got := DedupeAndSort(perm); !reflect.DeepEqual(got, want) {
				t.Errorf("permutation %d of %d hits in %q changed findings:\n got %s\nwant %s",
					i, len(raw), text, findingSpans(got), findingSpans(want))
			}
		}
	}
	if tried == 0 {
		t.Fatal("no catalog string produced two or more raw hits; the property was not exercised")
	}
}

// hitPermutations returns the reversal, every rotation, and seeded shuffles.
func hitPermutations(hits []Match) [][]Match {
	reversed := slices.Clone(hits)
	slices.Reverse(reversed)
	perms := [][]Match{reversed}
	for r := 1; r < len(hits); r++ {
		perms = append(perms, append(slices.Clone(hits[r:]), hits[:r]...))
	}
	for seed := range uint64(4) {
		shuffled := slices.Clone(hits)
		rng := rand.New(rand.NewPCG(seed, uint64(len(hits))))
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		perms = append(perms, shuffled)
	}
	return perms
}

func findingSpans(ms []Match) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.RuleID+"@"+strconv.Itoa(m.Start)+"-"+strconv.Itoa(m.End))
	}
	return out
}

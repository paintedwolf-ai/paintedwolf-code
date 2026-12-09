package secretmatch

import (
	"io/fs"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

// Detector hits arrive in map order, so the reported findings must not depend
// on the order of the raw hits for any catalog example or negative.
func TestDedupeAndSortIsIndependentOfHitOrder(t *testing.T) {
	m := loadBundled(t)
	for _, text := range catalogScreeningCorpus(t) {
		raw := m.screenLabeledRaw(t.Context(), "", text)
		if len(raw) < 2 {
			continue
		}
		want := DedupeAndSort(slices.Clone(raw))
		for i, perm := range hitPermutations(raw) {
			if got := DedupeAndSort(perm); !reflect.DeepEqual(got, want) {
				t.Errorf("permutation %d of %d hits in %q changed findings:\n got %s\nwant %s",
					i, len(raw), text, findingSpans(got), findingSpans(want))
			}
		}
	}
}

// catalogScreeningCorpus returns every vendored Kingfisher example and
// negative example, followed by the golden negatives.
func catalogScreeningCorpus(t *testing.T) []string {
	t.Helper()
	var corpus []string
	err := config.Walk(config.KingfisherCatalogDir, func(path config.Rel, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yml") {
			return walkErr
		}
		raw, err := config.Read(path)
		if err != nil {
			return err
		}
		var doc kingfisherDocument
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return err
		}
		for _, rule := range doc.Rules {
			corpus = append(corpus, rule.Examples...)
			corpus = append(corpus, rule.NegativeExamples...)
		}
		return nil
	})
	testutil.FailErr(t, "read Kingfisher examples", err)
	return append(corpus, goldenLines(t, "negatives.txt")...)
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

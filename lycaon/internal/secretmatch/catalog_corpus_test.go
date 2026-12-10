package secretmatch

import (
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type kingfisherExampleSet struct {
	Positive []string
	Negative []string
}

// kingfisherExamplesByRule returns every vendored rule's examples, including
// rules the importer skips.
func kingfisherExamplesByRule(t *testing.T) map[string]kingfisherExampleSet {
	t.Helper()
	docs, err := readKingfisherDocuments()
	testutil.FailErr(t, "read Kingfisher documents", err)
	out := make(map[string]kingfisherExampleSet)
	for _, source := range docs {
		for _, rule := range source.doc.Rules {
			set := out[rule.ID]
			set.Positive = append(set.Positive, rule.Examples...)
			set.Negative = append(set.Negative, rule.NegativeExamples...)
			out[rule.ID] = set
		}
	}
	return out
}

// catalogScreeningCorpus returns every Kingfisher example and negative example
// in rule ID order, followed by the golden negatives.
func catalogScreeningCorpus(t *testing.T) []string {
	t.Helper()
	examples := kingfisherExamplesByRule(t)
	var corpus []string
	for _, id := range slices.Sorted(maps.Keys(examples)) {
		corpus = append(corpus, examples[id].Positive...)
		corpus = append(corpus, examples[id].Negative...)
	}
	return append(corpus, goldenLines(t, "negatives.txt")...)
}

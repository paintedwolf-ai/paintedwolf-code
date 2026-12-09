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

// parityContextBytes is the transcript context on each side of an embedded
// positive example: enough for matches to reach across it.
const parityContextBytes = 256

// parityCorpus returns the acceptance parity corpus: the catalog screening
// corpus, every benchmark transcript message (64 KB covers each message kind),
// and each positive example embedded in transcript context.
func parityCorpus(t *testing.T) []string {
	t.Helper()
	corpus := catalogScreeningCorpus(t)
	var contexts []string
	for _, gen := range transcriptGenerators {
		for _, message := range gen.build(64 << 10) {
			corpus = append(corpus, message.text)
			contexts = append(contexts, message.text)
		}
	}
	examples := kingfisherExamplesByRule(t)
	i := 0
	for _, id := range slices.Sorted(maps.Keys(examples)) {
		for _, positive := range examples[id].Positive {
			text := contexts[i%len(contexts)]
			before := text[:min(len(text), parityContextBytes)]
			after := text[len(before):min(len(text), 2*parityContextBytes)]
			corpus = append(corpus, before+" "+positive+" "+after)
			i++
		}
	}
	return corpus
}

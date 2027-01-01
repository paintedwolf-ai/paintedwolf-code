package pythoncatalog

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/textrank"
)

const (
	maxClosestOffers = 3
	// closestBand keeps offers that score at least this share of the best one.
	closestBand = 0.5
	// commonWordShare is the share of offers above which a word tells nothing.
	commonWordShare = 0.25
	minSharedWords  = 2
)

// helpOffer is one thing help can show: a package or a usage example.
type helpOffer struct {
	names        []string
	text         string
	distribution *DistributionRecord
	example      *CapabilityExample
}

func helpOffers(manifest ImageManifest) []helpOffer {
	var out []helpOffer
	guidance := mustHelpText().guidance
	for _, d := range manifest.PublicDistributions() {
		names := append([]string{d.Name, d.NormalizedName}, d.Imports...)
		words := slices.Concat(names, []string{guidance.taskSummary(manifest, d.NormalizedName)}, d.Features)
		out = append(out, helpOffer{names: names, text: strings.Join(words, "\n"), distribution: &d})
	}
	for _, ex := range OnDemandExamples() {
		if !exampleAvailableInManifest(manifest, ex) {
			continue
		}
		names := []string{ex.ID, ex.Distribution, ex.StdlibModule}
		words := slices.Concat(names, []string{ex.Title, ex.Remark.in(manifest)}, ex.TaskPhrases)
		out = append(out, helpOffer{names: names, text: strings.Join(words, "\n"), example: &ex})
	}
	return out
}

// closestHelp returns what shares the most words with a query that nothing
// matches whole. An offer counts when the query names it, or shares at least
// two words with it of which one is telling: in a small image even the subject
// of a query can be common.
func closestHelp(manifest ImageManifest, query string) ([]DistributionRecord, []CapabilityExample) {
	offers := helpOffers(manifest)
	words := make([]map[string]struct{}, len(offers))
	held := map[string]int{}
	for i, offer := range offers {
		words[i] = map[string]struct{}{}
		for _, word := range textrank.AnalyzeQuery(offer.text, false, true) {
			words[i][word] = struct{}{}
			held[word]++
		}
	}
	known := slices.DeleteFunc(textrank.AnalyzeQuery(query, false, true), func(word string) bool { return held[word] == 0 })
	docs := make([][]textrank.Field, len(offers))
	for i, offer := range offers {
		docs[i] = []textrank.Field{{Text: offer.text, Weight: 1}}
	}
	scores := textrank.FieldScores(strings.Join(known, " "), docs, textrank.Options{Stem: true, K1: textrank.DefaultK1, B: textrank.DefaultB})
	named := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return strings.ContainsRune(" \t\n,;:!?()[]{}\"'`", r) })
	var order []int
	for _, i := range textrank.StableOrderByScore(scores) {
		shared, telling := 0, false
		for _, word := range known {
			if _, ok := words[i][word]; ok {
				shared++
				telling = telling || float64(held[word]) <= commonWordShare*float64(len(offers))
			}
		}
		byName := slices.ContainsFunc(offers[i].names, func(name string) bool {
			return name != "" && slices.Contains(named, strings.ToLower(name))
		})
		if byName || telling && shared >= minSharedWords {
			order = append(order, i)
		}
	}
	var distributions []DistributionRecord
	var examples []CapabilityExample
	for n, i := range order {
		if n == maxClosestOffers || scores[i] < closestBand*scores[order[0]] {
			break
		}
		if offers[i].distribution != nil {
			distributions = append(distributions, *offers[i].distribution)
		} else {
			examples = append(examples, *offers[i].example)
		}
	}
	return distributions, examples
}

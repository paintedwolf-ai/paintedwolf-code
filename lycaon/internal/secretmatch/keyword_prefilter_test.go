package secretmatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/detect/budget"
	"github.com/zricethezav/gitleaks/v8/regexp"
)

// catalogTexts returns the Kingfisher positives, the golden negatives, and
// the synthetic transcript messages.
func catalogTexts(t *testing.T) (positives, others []string) {
	t.Helper()
	examples := kingfisherExamplesByRule(t)
	for _, id := range slices.Sorted(maps.Keys(examples)) {
		positives = append(positives, examples[id].Positive...)
	}
	others = goldenLines(t, "negatives.txt")
	for _, message := range syntheticTranscript(180 << 10) {
		others = append(others, message.text)
	}
	return positives, others
}

// keywordCorpus adds each positive embedded in transcript context to the
// catalog texts.
func keywordCorpus(t *testing.T) []string {
	t.Helper()
	positives, others := catalogTexts(t)
	transcript := syntheticTranscript(180 << 10)
	corpus := slices.Concat(positives, others)
	for i, positive := range positives {
		prefix := transcript[i%len(transcript)].text
		corpus = append(corpus, prefix[:min(len(prefix), 2048)]+"\n"+positive+"\n")
	}
	return corpus
}

func catalogKeywords(t *testing.T) []string {
	t.Helper()
	_, cfg, _, err := buildMatcherTemplate(Bundled())
	testutil.FailErr(t, "build bundled config", err)
	return slices.Sorted(maps.Keys(cfg.Keywords))
}

func prefilterLimits(work int64) budget.Limits {
	return budget.Limits{MaxInputBytes: 1 << 24, MaxAllocationBytes: 1 << 30, MaxWork: work, MaxMatches: 1 << 20}
}

// gateProbe builds a detector whose only rules are path-only rules gated by
// one keyword each, so its findings name exactly the keywords the prefilter
// reports present.
func gateProbe(keywords []string) *detect.Detector {
	cfg := gconfig.Config{Rules: map[string]gconfig.Rule{}, Keywords: map[string]struct{}{}}
	anyPath := regexp.MustCompile(`^`)
	for i, keyword := range keywords {
		id := fmt.Sprintf("keyword-%d", i)
		cfg.Rules[id] = gconfig.Rule{RuleID: id, Path: anyPath, Keywords: []string{keyword}}
		cfg.Keywords[keyword] = struct{}{}
	}
	return detect.NewDetector(cfg)
}

// The trie prefilter opens exactly the gates per-keyword containment would,
// with and without a budget meter.
func TestKeywordPrefilterMatchesPerKeywordContainment(t *testing.T) {
	keywords := catalogKeywords(t)
	probe := gateProbe(keywords)
	ctx := context.Background()
	for _, text := range keywordCorpus(t) {
		normalized := gconfig.FoldKeyword(text)
		want := map[string]bool{}
		for i, keyword := range keywords {
			if strings.Contains(normalized, keyword) {
				want[fmt.Sprintf("keyword-%d", i)] = true
			}
		}
		unmetered := map[string]bool{}
		//nolint:staticcheck // The detector does not expose a replacement fragment.
		for _, f := range probe.DetectContext(ctx, detect.Fragment{Raw: text}) {
			unmetered[f.RuleID] = true
		}
		//nolint:staticcheck // The detector does not expose a replacement fragment.
		bounded, err := probe.DetectBounded(ctx, detect.Fragment{Raw: text}, prefilterLimits(1<<40))
		testutil.FailErr(t, "bounded prefilter", err)
		metered := map[string]bool{}
		for _, f := range bounded {
			metered[f.RuleID] = true
		}
		if !maps.Equal(unmetered, want) || !maps.Equal(metered, want) {
			t.Fatalf("prefilter gates differ from containment in %q:\nunmetered %v\nmetered %v\nwant %v", text, unmetered, metered, want)
		}
	}
}

// overlappingOccurrences counts every position where keyword starts in text,
// which is the number of trie callbacks it contributes.
func overlappingOccurrences(text, keyword string) int64 {
	var n int64
	for {
		at := strings.Index(text, keyword)
		if at < 0 {
			return n
		}
		n++
		text = text[at+1:]
	}
}

// P1: the prefilter charges one unit per normalized byte plus one per trie
// callback, with no per-keyword term, for the whole catalog keyword set and
// for a subset of it.
func TestKeywordPrefilterWorkIsIndependentOfKeywordCount(t *testing.T) {
	full := catalogKeywords(t)
	var subset []string
	for i := 0; i < len(full); i += 2 {
		subset = append(subset, full[i])
	}
	ctx := context.Background()
	positives, others := catalogTexts(t)
	corpus := slices.Concat(positives, others)
	for name, keywords := range map[string][]string{"catalog": full, "half catalog": subset} {
		// No rules: the bounded detector's only work is the prefilter.
		cfg := gconfig.Config{Rules: map[string]gconfig.Rule{}, Keywords: map[string]struct{}{}}
		for _, keyword := range keywords {
			cfg.Keywords[keyword] = struct{}{}
		}
		d := detect.NewDetector(cfg)
		for _, text := range corpus {
			normalized := gconfig.FoldKeyword(text)
			want := int64(len(normalized))
			for _, keyword := range keywords {
				want += overlappingOccurrences(normalized, keyword)
			}
			//nolint:staticcheck // The detector does not expose a replacement fragment.
			if _, err := d.DetectBounded(ctx, detect.Fragment{Raw: text}, prefilterLimits(want)); err != nil {
				t.Fatalf("%s keywords: prefilter over %d bytes exceeded %d work: %v", name, len(normalized), want, err)
			}
			//nolint:staticcheck // The detector does not expose a replacement fragment.
			_, err := d.DetectBounded(ctx, detect.Fragment{Raw: text}, prefilterLimits(want-1))
			var refused *budget.Error
			if !errors.As(err, &refused) || refused.Resource != "work" {
				t.Fatalf("%s keywords: prefilter over %d bytes charged less than %d work: %v", name, len(normalized), want, err)
			}
		}
	}
}

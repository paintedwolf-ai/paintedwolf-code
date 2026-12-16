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

func catalogKeywords(t *testing.T) []string {
	t.Helper()
	_, cfg, _, err := buildMatcherTemplate(bundledUnits(t))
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
	for _, text := range parityCorpus(t) {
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

// A canonical fragment is inspected once before the trie walks it. A changed
// fragment also copies or revisits every source byte to emit its folded form.
func prefilterWork(raw, folded string, keywords []string) int64 {
	work := int64(len(raw)) + int64(len(folded))
	if raw != folded {
		work += int64(len(raw))
	}
	for _, keyword := range keywords {
		work += overlappingOccurrences(folded, keyword)
	}
	return work
}

// Dispatch visits the rule and checks through the first present keyword,
// or all its keywords when none is present.
func ruleDispatchWork(folded string, gate []string) (work int64, open bool) {
	first := slices.IndexFunc(gate, func(keyword string) bool { return strings.Contains(folded, keyword) })
	if first >= 0 {
		return int64(1 + first + 1), true
	}
	return int64(1 + len(gate)), len(gate) == 0
}

func requireExactDetectorWork(t *testing.T, d *detect.Detector, text string, want int64) {
	t.Helper()
	//nolint:staticcheck // DetectBounded requires a detector fragment.
	fragment := detect.Fragment{Raw: text}
	if _, err := d.DetectBounded(t.Context(), fragment, prefilterLimits(want)); err != nil {
		t.Fatalf("work budget %d should suffice for %d raw bytes: %v", want, len(text), err)
	}
	findings, err := d.DetectBounded(t.Context(), fragment, prefilterLimits(want-1))
	var refused *budget.Error
	if !errors.As(err, &refused) || refused.Resource != "work" || findings != nil {
		t.Fatalf("work budget %d should refuse without findings, got %v, %v", want-1, findings, err)
	}
}

// P1: fold passes, the trie walk and its callbacks have no per-keyword term.
func TestKeywordPrefilterWorkIsIndependentOfKeywordCount(t *testing.T) {
	full := catalogKeywords(t)
	var subset []string
	for i := 0; i < len(full); i += 2 {
		subset = append(subset, full[i])
	}
	corpus := parityCorpus(t)
	for name, keywords := range map[string][]string{"catalog": full, "half catalog": subset} {
		// No rules: the bounded detector's only work is the prefilter.
		cfg := gconfig.Config{Rules: map[string]gconfig.Rule{}, Keywords: map[string]struct{}{}}
		for _, keyword := range keywords {
			cfg.Keywords[keyword] = struct{}{}
		}
		d := detect.NewDetector(cfg)
		t.Run(name, func(t *testing.T) {
			for _, text := range corpus {
				normalized := gconfig.FoldKeyword(text)
				requireExactDetectorWork(t, d, text, prefilterWork(text, normalized, keywords))
			}
		})
	}
}

// Every subset of these keywords exercises both single and shared gates in
// opposite orders. A path-only rule has a fixed evaluation charge per raw byte.
func TestDetectorWorkIncludesEachVisitedRuleAndGateProbe(t *testing.T) {
	t.Parallel()
	keywords := []string{"alpha", "beta", "gamma"}
	gates := [][]string{keywords, {"gamma", "beta", "alpha"}, nil}
	for _, catalog := range [][][]string{gates[:1], gates} {
		cfg := gconfig.Config{Rules: map[string]gconfig.Rule{}}
		for i, gate := range catalog {
			id := fmt.Sprintf("path-%d", i)
			cfg.Rules[id] = gconfig.Rule{RuleID: id, Path: regexp.MustCompile("^$"), Keywords: gate}
		}
		d := detect.NewDetector(cfg)
		for subset := 0; subset < 1<<len(keywords); subset++ {
			raw := "public"
			for i, keyword := range keywords {
				if subset&(1<<i) != 0 {
					raw += " " + keyword
				}
			}
			for _, text := range []string{raw, strings.ToUpper(raw), raw + "ſ", raw + "\xff"} {
				folded := gconfig.FoldKeyword(text)
				want := prefilterWork(text, folded, keywords)
				for _, gate := range catalog {
					visit, open := ruleDispatchWork(folded, gate)
					want += visit
					if open {
						want += int64(len(text))
					}
				}
				requireExactDetectorWork(t, d, text, want)
			}
		}
	}
}

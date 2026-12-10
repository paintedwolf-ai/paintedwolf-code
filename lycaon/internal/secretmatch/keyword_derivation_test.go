package secretmatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/detect/budget"
	"github.com/zricethezav/gitleaks/v8/report"
)

// Each node kind contributes what it guarantees about every match.
func TestDerivedKeywordsFollowPatternStructure(t *testing.T) {
	for _, tc := range []struct {
		node, pattern string
		want          []string
	}{
		{"case-insensitive literal", `(?i)Bearer`, []string{"bearer"}},
		{"small class multiplies the run", `\$2[abxy]\$`, []string{"$2a$", "$2b$", "$2x$", "$2y$"}},
		{"class at the rune cap", `[a-p]ab`, []string{
			"aab", "bab", "cab", "dab", "eab", "fab", "gab", "hab", "iab", "jab", "kab", "lab", "mab", "nab", "oab", "pab",
		}},
		{"class over the rune cap ends the run", `[a-q]ab`, nil},
		{"empty class", `[^\x00-\x{10FFFF}]secret`, []string{"secret"}},
		{"any-char bounds the prefix", `token.{0,8}[0-9a-f]{32}`, []string{"token"}},
		{"zero-width assertion keeps the run", `(?:\b|_)xoxb-`, []string{"xoxb-"}},
		{"capture", `(glpat-)[0-9a-zA-Z_-]{20}`, []string{"glpat-"}},
		{"optional piece", `(?i)ak-?id[0-9a-z]{16}`, []string{"ak-id", "akid"}},
		{"star bounds the prefix", `secret[ \t]*=`, []string{"secret"}},
		{"unbounded repeat", `(?i)A{10,}`, []string{"aaaaaaaaaa"}},
		{"plus contains its child", `[0-9]+(?:token-)+[0-9]+`, []string{"token-"}},
		{"alternation of words", `(?i)\b(?:hashicorp|vault|token|key|secret)\b[a-z0-9]{24}`, []string{"hashicorp", "key", "secret", "token", "vault"}},
		{"factored alternation", `(?i)(?:\b|_)(?:AWS|AMAZON|AMZN|A3T[A-Z0-9]|AKIA|ASIA)`, []string{"a3t", "akia", "amazon", "amzn", "asia", "aws"}},
		{"alternation of short branches", `(?:api_org|hf)_[a-z]{34}`, []string{"api_org_", "hf_"}},
		{"alternation with a short branch", `(?:token|ab)[a-z]{8}`, nil},
		{"non-ASCII fold orbit", `(?i)σtoken`, []string{"ςtoken", "σtoken"}},
	} {
		if got := derivedKeywords(tc.pattern); !slices.Equal(got, tc.want) {
			t.Errorf("%s: derivedKeywords(%q) = %q, want %q", tc.node, tc.pattern, got, tc.want)
		}
	}
}

// A case-insensitive literal or class matches every member of a rune's fold
// orbit, so every member's folded spelling contains a derived keyword.
func TestDerivedKeywordsCoverEveryFoldOrbitMember(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) || unicode.SimpleFold(r) == r {
			continue
		}
		for _, pattern := range []string{`(?i)` + string(r) + `key`, `(?i)[` + string(r) + `]key`} {
			keywords := derivedKeywords(pattern)
			if len(keywords) == 0 {
				t.Fatalf("%q derived no keywords", pattern)
			}
			for f := unicode.SimpleFold(r); ; f = unicode.SimpleFold(f) {
				if !containsAnyKeyword(gconfig.FoldKeyword(string(f)+"KEY"), keywords) {
					t.Fatalf("%q matches %U but no keyword in %q covers it", pattern, f, keywords)
				}
				if f == r {
					break
				}
			}
		}
	}
}

func containsAnyKeyword(folded string, keywords []string) bool {
	for _, keyword := range keywords {
		if strings.Contains(folded, keyword) {
			return true
		}
	}
	return false
}

// Acceptance P3: derived keywords are long, few, folded and irredundant, so a
// gate opens only on text that resembles the rule.
func TestDerivedKingfisherKeywordsAreSelective(t *testing.T) {
	catalog, err := bundledKingfisherCatalog()
	testutil.FailErr(t, "load Kingfisher catalog", err)
	for _, rule := range catalog.rules {
		if len(rule.keywords) > keywordSetMaxMembers {
			t.Errorf("%s has %d keywords", rule.id, len(rule.keywords))
		}
		for _, keyword := range rule.keywords {
			if utf8.RuneCountInString(keyword) < keywordMinRunes || gconfig.FoldKeyword(keyword) != keyword {
				t.Errorf("%s keyword %q is short or unfolded", rule.id, keyword)
			}
			for _, other := range rule.keywords {
				if other != keyword && strings.Contains(keyword, other) {
					t.Errorf("%s keyword %q contains keyword %q", rule.id, keyword, other)
				}
			}
		}
	}
}

// Acceptance 4: every match of a keyed rule's ungated regex contains one of
// its keywords after folding, so the gate cannot hide a match.
func TestDerivedKingfisherKeywordsAreSound(t *testing.T) {
	t.Parallel()
	catalog, err := bundledKingfisherCatalog()
	testutil.FailErr(t, "load Kingfisher catalog", err)
	corpus := parityCorpus(t)
	matches := 0
	for _, rule := range catalog.rules {
		if len(rule.keywords) == 0 {
			continue
		}
		for _, text := range corpus {
			for _, span := range rule.regex.FindAllStringIndex(text, -1) {
				matches++
				if match := text[span[0]:span[1]]; !containsAnyKeyword(gconfig.FoldKeyword(match), rule.keywords) {
					t.Errorf("%s matches %q, which contains none of %q", rule.id, match, rule.keywords)
				}
			}
		}
	}
	if matches == 0 {
		t.Fatal("no keyed rule matched the parity corpus; soundness was not exercised")
	}
}

// Acceptance P2: a keyed rule is evaluated exactly when one of its keywords
// is present. A detector holding only that rule charges the prefilter's work
// (one unit per folded byte and per keyword occurrence) and nothing more
// while the gate is closed; evaluating the rule charges at least one unit more.
func TestKingfisherKeywordGatesOpenOnlyOnTheirKeywords(t *testing.T) {
	profile, err := BuildScannerProfile(Bundled())
	testutil.FailErr(t, "BuildScannerProfile", err)
	corpus := catalogScreeningCorpus(t)
	folded := make([]string, len(corpus))
	for i, text := range corpus {
		folded[i] = gconfig.FoldKeyword(text)
	}
	ctx := context.Background()
	opened, closed := 0, 0
	cfg := profile.Config()
	for _, id := range slices.Sorted(maps.Keys(cfg.Rules)) {
		rule := cfg.Rules[id]
		if !isKingfisherRule(rule) || len(rule.Keywords) == 0 {
			continue
		}
		single := gconfig.Config{Rules: map[string]gconfig.Rule{id: rule}, Keywords: map[string]struct{}{}}
		for _, keyword := range rule.Keywords {
			single.Keywords[keyword] = struct{}{}
		}
		d := detect.NewDetector(single)
		for i, text := range corpus {
			if text == "" {
				continue
			}
			prefilterWork := int64(len(folded[i]))
			for _, keyword := range rule.Keywords {
				prefilterWork += overlappingOccurrences(folded[i], keyword)
			}
			//nolint:staticcheck // The detector does not expose a replacement fragment.
			_, err := d.DetectBounded(ctx, detect.Fragment{Raw: text}, prefilterLimits(prefilterWork))
			var refused *budget.Error
			evaluated := errors.As(err, &refused) && refused.Resource == "work"
			if !evaluated {
				testutil.FailErr(t, id+" bounded detection", err)
			}
			if open := containsAnyKeyword(folded[i], rule.Keywords); open != evaluated {
				t.Fatalf("%s with keywords %q: gate open=%t but rule evaluated=%t on %q", id, rule.Keywords, open, evaluated, text)
			}
			if evaluated {
				opened++
			} else {
				closed++
			}
		}
	}
	if opened == 0 || closed == 0 {
		t.Fatalf("gates opened %d and stayed closed %d times; both must be exercised", opened, closed)
	}
}

func isKingfisherRule(rule gconfig.Rule) bool {
	return strings.HasPrefix(rule.RuleID, "kingfisher.")
}

// Acceptance 5: derived keywords only skip work. Every surface reports the
// same raw findings per rule, and the same deduplicated findings, as it does
// with every Kingfisher rule ungated.
func TestKingfisherKeywordsPreserveFindings(t *testing.T) {
	t.Parallel()

	tpl, cfg, confusions, err := buildMatcherTemplate(Bundled())
	testutil.FailErr(t, "build bundled matcher", err)
	gated := cloneMatcherTemplate(tpl, cfg, confusions)
	ungatedCfg := ungatedConfig(cfg, isKingfisherRule)
	ungated := cloneMatcherTemplate(tpl, ungatedCfg, confusions)
	ungated.detector = detect.NewDetector(ungatedCfg)
	ungated.detector.MaxDecodeDepth = tpl.detector.MaxDecodeDepth

	profile, err := BuildScannerProfile(Bundled())
	testutil.FailErr(t, "BuildScannerProfile", err)
	scanner := detect.NewDetector(profile.Config())
	ungatedScanner := detect.NewDetector(ungatedConfig(profile.Config(), isKingfisherRule))

	bounded := func(m *Matcher) func(*testing.T, string) []string {
		return func(t *testing.T, text string) []string {
			findings, err := m.boundedFindings(context.Background(), text, StreamMemoryBytes, StreamDetectorWork, nil, nil)
			testutil.FailErr(t, "bounded detection", err)
			return findingKeys(findings)
		}
	}
	ocr := func(m *Matcher) func(context.Context, string, string) []Match {
		return func(ctx context.Context, _, text string) []Match { return screenOCRRaw(ctx, m, text) }
	}
	corpus := parityCorpus(t)
	// One pass over the corpus per surface; surfaces are independent, so
	// they run in parallel.
	for _, surface := range []struct {
		name           string
		gated, ungated func(*testing.T, string) []string
	}{
		{"outbound matcher", matchScreen(gated.screenLabeledRaw), matchScreen(ungated.screenLabeledRaw)},
		{"OCR detector", matchScreen(ocr(gated)), matchScreen(ocr(ungated))},
		{"bounded detector", bounded(gated), bounded(ungated)},
		{"scanner profile", detectorScreen(scanner), detectorScreen(ungatedScanner)},
	} {
		t.Run(surface.name, func(t *testing.T) {
			t.Parallel()
			found := 0
			for _, text := range corpus {
				want, got := surface.ungated(t, text), surface.gated(t, text)
				found += len(want)
				if !slices.Equal(got, want) {
					t.Errorf("findings differ with keywords on %q:\n got %q\nwant %q", text, got, want)
				}
			}
			if found == 0 {
				t.Fatal("nothing found in the parity corpus; parity was not exercised")
			}
		})
	}
}

// matchScreen reports a matcher's raw hits in span order, then its
// deduplicated findings.
func matchScreen(screen func(ctx context.Context, label, text string) []Match) func(*testing.T, string) []string {
	return func(_ *testing.T, text string) []string {
		raw := screen(context.Background(), "", text)
		keys := findingSpans(raw)
		slices.Sort(keys)
		return append(keys, findingSpans(DedupeAndSort(slices.Clone(raw)))...)
	}
}

func detectorScreen(d *detect.Detector) func(*testing.T, string) []string {
	return func(_ *testing.T, text string) []string {
		//nolint:staticcheck // The detector does not expose a replacement fragment.
		return findingKeys(d.DetectContext(context.Background(), detect.Fragment{Raw: text}))
	}
}

// findingKeys identifies detector findings by rule and position, in order.
func findingKeys(findings []report.Finding) []string {
	keys := make([]string, len(findings))
	for i, f := range findings {
		keys[i] = fmt.Sprintf("%s@%d:%d-%d:%d", f.RuleID, f.StartLine, f.StartColumn, f.EndLine, f.EndColumn)
	}
	slices.Sort(keys)
	return keys
}

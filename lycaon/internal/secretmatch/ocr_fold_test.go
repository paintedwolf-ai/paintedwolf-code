package secretmatch

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
)

// The unexpanded regexp is the oracle for case equivalence. A substitution
// may use one OCR class reached from the original spelling.
func TestOCRRegexAndKeywordGatesPreserveFoldedSpelling(t *testing.T) {
	t.Parallel()
	bundled, err := bundledOCRConfusions()
	testutil.FailErr(t, "load OCR classes", err)
	overlapping, err := parseOCRConfusions([]byte(`version: 1
classes:
  - glyphs: ["Σ", "3"]
    reason: synthetic class
  - glyphs: ["ς", "4"]
    reason: overlaps the first after folding
`))
	testutil.FailErr(t, "parse overlapping OCR classes", err)
	for _, catalog := range []ocrConfusionCatalog{bundled, overlapping} {
		candidates := ocrFoldCandidates(catalog)
		for _, fold := range []string{"", "(?i)"} {
			for _, source := range candidates {
				literal := fmt.Sprintf(`\x{%X}`, source)
				for _, atom := range []string{literal, "[" + literal + "☃]"} {
					original := regexp.MustCompile(fold + "^z9" + atom + "x$")
					rule := gconfig.Rule{RuleID: "fixture", Regex: original, Keywords: []string{"z9" + string(source), "z9☃"}}
					cfg := gconfig.Config{Rules: map[string]gconfig.Rule{rule.RuleID: rule}, OrderedRules: []string{rule.RuleID}}
					detector := buildOCRDetector(cfg, catalog)
					expanded := detector.Config.Rules[rule.RuleID]
					for _, candidate := range candidates {
						text := "z9" + string(candidate) + "x"
						want := ocrAcceptsSpelling(original, catalog.classes, fold, candidate)
						if got := expanded.Regex.MatchString(text); got != want {
							t.Fatalf("OCR expansion of %q on %q matched=%t, want %t", original, text, got, want)
						}
						if want {
							if !containsAnyKeyword(gconfig.FoldKeyword(text), expanded.Keywords) || !detectsRule(detector, rule.RuleID, text) {
								t.Fatalf("OCR keyword gate lost %q on %q", original, text)
							}
						}
					}
				}
			}
		}
	}
}

func ocrAcceptsSpelling(original *regexp.Regexp, classes [][]rune, fold string, candidate rune) bool {
	if original.MatchString("z9" + string(candidate) + "x") {
		return true
	}
	for _, class := range classes {
		originalMember, candidateMember := false, false
		for _, member := range class {
			originalMember = originalMember || original.MatchString("z9"+string(member)+"x")
			candidateMember = candidateMember || candidate == member || (fold != "" && strings.EqualFold(string(candidate), string(member)))
		}
		if originalMember && candidateMember {
			return true
		}
	}
	return false
}

func ocrFoldCandidates(c ocrConfusionCatalog) []rune {
	// Include directional mappings to guard the distinction between the
	// regexp's simple-fold orbit and the broader keyword normalization.
	candidates := []rune{'☃'}
	related := map[rune]bool{}
	for glyph := range c.partners {
		related[gconfig.FoldKeywordRune(glyph)] = true
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if related[gconfig.FoldKeywordRune(r)] {
			candidates = append(candidates, r)
		}
	}
	slices.Sort(candidates)
	return slices.Compact(candidates)
}

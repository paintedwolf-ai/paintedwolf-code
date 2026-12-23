package secretmatch

import (
	"context"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
)

func TestKeywordFoldPreservesEveryCaseRelation(t *testing.T) {
	t.Parallel()
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		folded := gconfig.FoldKeywordRune(r)
		if utf8.RuneLen(folded) > utf8.RuneLen(r) {
			t.Fatalf("folding %U into %U expanded its encoding", r, folded)
		}
		if r < utf8.RuneSelf && folded != unicode.ToLower(r) {
			t.Fatalf("folding ASCII %U produced %U", r, folded)
		}
		for _, related := range [...]rune{folded, unicode.SimpleFold(r), unicode.ToLower(r), unicode.ToUpper(r), unicode.ToTitle(r)} {
			if got := gconfig.FoldKeywordRune(related); got != folded {
				t.Fatalf("folding %U and %U produced %U and %U", r, related, folded, got)
			}
		}
	}
}

func TestFoldedKeywordEncodingsAgree(t *testing.T) {
	var input, want strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if utf8.ValidRune(r) {
			input.WriteRune(r)
			want.WriteRune(gconfig.FoldKeywordRune(r))
		}
	}
	// Each invalid byte decodes as a replacement rune in the regex matcher.
	for b := utf8.RuneSelf; b <= 255; b++ {
		input.WriteByte(byte(b))
		input.WriteByte(' ')
		want.WriteRune(utf8.RuneError)
		want.WriteByte(' ')
	}
	if got := gconfig.FoldKeyword(input.String()); got != want.String() {
		t.Fatal("string fold differs from folding decoded runes")
	}
	canonical := want.String()
	if allocs := testing.AllocsPerRun(3, func() { _ = gconfig.FoldKeyword(canonical) }); allocs != 0 {
		t.Fatalf("folding canonical text allocated %g times", allocs)
	}
	const prefix = "prefix "
	if got := gconfig.AppendFoldedKeyword([]byte(prefix), []byte(input.String())); string(got) != prefix+want.String() {
		t.Fatal("appended fold differs from folding decoded runes")
	}
}

// foldSubstitutes maps each ASCII letter to the non-ASCII runes (?i) matches as it.
func foldSubstitutes() map[rune][]rune {
	out := map[rune][]rune{}
	for letter := 'a'; letter <= 'z'; letter++ {
		for r := unicode.SimpleFold(letter); r != letter; r = unicode.SimpleFold(r) {
			if r >= utf8.RuneSelf {
				out[letter] = append(out[letter], r)
			}
		}
	}
	return out
}

// ungatedConfig copies cfg with the keywords of every rule ungate selects removed.
func ungatedConfig(cfg gconfig.Config, ungate func(gconfig.Rule) bool) gconfig.Config {
	rules := make(map[string]gconfig.Rule, len(cfg.Rules))
	for id, rule := range cfg.Rules {
		if ungate(rule) {
			rule.Keywords = nil
		}
		rules[id] = rule
	}
	cfg.Rules = rules
	cfg.OrderedRules = slices.Clone(cfg.OrderedRules)
	rebuildConfigIndexes(&cfg)
	return cfg
}

func detectsRule(d *detect.Detector, ruleID, text string) bool {
	//nolint:staticcheck // The detector does not expose a replacement fragment.
	for _, f := range d.DetectContext(context.Background(), detect.Fragment{Raw: text}) {
		if f.RuleID == ruleID {
			return true
		}
	}
	return false
}

// A keyword occurrence spelled with a rune (?i) folds to an ASCII letter still
// opens the keyword gate: the gated detector finds every positive example
// variant that the same rule finds ungated.
func TestFoldedKeywordOccurrencesStillGateTheirRules(t *testing.T) {
	_, cfg, _, err := buildMatcherTemplate(bundledUnits(t))
	testutil.FailErr(t, "build bundled config", err)
	gated := detect.NewDetector(cfg)
	ungated := detect.NewDetector(ungatedConfig(cfg, func(gconfig.Rule) bool { return true }))
	substitutes := foldSubstitutes()
	examples := kingfisherExamplesByRule(t)

	ids := make([]string, 0, len(cfg.Rules))
	for id := range cfg.Rules {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tried := 0
	for _, id := range ids {
		rule := cfg.Rules[id]
		for _, example := range examples[id].Positive {
			lower := strings.ToLower(example)
			if len(lower) != len(example) {
				continue
			}
			for _, keyword := range rule.Keywords {
				at := strings.Index(lower, keyword)
				if at < 0 {
					continue
				}
				for letter, runes := range substitutes {
					if !strings.ContainsRune(keyword, letter) {
						continue
					}
					for _, sub := range runes {
						occurrence := strings.NewReplacer(string(letter), string(sub), string(unicode.ToUpper(letter)), string(sub)).
							Replace(example[at : at+len(keyword)])
						variant := example[:at] + occurrence + example[at+len(keyword):]
						if !detectsRule(ungated, id, variant) {
							continue
						}
						tried++
						if !detectsRule(gated, id, variant) {
							t.Errorf("%s: keyword %q spelled %q no longer gates the rule in %q", id, keyword, occurrence, variant)
						}
					}
				}
			}
		}
	}
	if tried == 0 {
		t.Fatal("no positive example yielded a folded keyword variant its rule matches")
	}
}

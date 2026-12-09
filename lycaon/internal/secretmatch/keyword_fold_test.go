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
	"github.com/zricethezav/gitleaks/v8/regexp"
)

// asciiFoldMember returns the lowercase ASCII letter in r's simple fold orbit.
func asciiFoldMember(r rune) (rune, bool) {
	f := r
	for {
		if f < utf8.RuneSelf && unicode.IsLetter(f) {
			return unicode.ToLower(f), true
		}
		if f = unicode.SimpleFold(f); f == r {
			return 0, false
		}
	}
}

// Keyword search folds case exactly as (?i) does wherever an ASCII letter is
// reachable, and lowercases every other rune.
func TestKeywordFoldReachesTheASCIIMemberOfEveryFoldOrbit(t *testing.T) {
	caseless := map[rune]*regexp.Regexp{}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		want := string(unicode.ToLower(r))
		letter, ok := asciiFoldMember(r)
		if ok {
			want = string(letter)
			re := caseless[letter]
			if re == nil {
				re = regexp.MustCompile(`(?i)^` + want + `$`)
				caseless[letter] = re
			}
			if !re.MatchString(string(r)) {
				t.Fatalf("(?i)%s does not match U+%04X; fold orbit and regex disagree", want, r)
			}
		}
		if got := gconfig.FoldKeyword(string(r)); got != want {
			t.Fatalf("FoldKeyword(U+%04X) = %q, want %q", r, got, want)
		}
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
	_, cfg, _, err := buildMatcherTemplate(Bundled())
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

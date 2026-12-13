package secretmatch

import (
	"maps"
	"regexp/syntax"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
)

// Compare each boundary with an independently enumerated finite language.
// A width that overflows may not hide the narrower edges used by neighbours.
func TestFoldedBoundariesDescribeTheLanguageAtEveryWidth(t *testing.T) {
	t.Parallel()
	type language struct {
		pattern string
		words   []string
	}
	classes := []language{{"(?:)", []string{""}}, {"bc?", []string{"b", "bc"}}, {"(?i:Σ)", []string{"Σ", "σ", "ς"}}}
	for _, size := range []int{4, 5, 13, 64, 65} {
		var letters []string
		for i := range size {
			letters = append(letters, string(rune('一'+i)))
		}
		classes = append(classes, language{"[" + strings.Join(letters, "") + "]", letters})
	}
	for _, a := range classes {
		for _, b := range classes {
			var joined []string
			for _, left := range a.words {
				for _, right := range b.words {
					joined = append(joined, left+right)
				}
			}
			for _, lang := range []language{
				{a.pattern + b.pattern, joined},
				{"(?:" + a.pattern + "|" + b.pattern + ")", append(slices.Clone(a.words), b.words...)},
			} {
				checkBoundaryLanguage(t, lang.pattern, lang.words)
			}
		}
	}
	checkBoundaryLanguage(t, "(?:ab?){0,3}", []string{"", "a", "ab", "aa", "aab", "aba", "abab", "aaa", "aaab", "aaba", "aabab", "abaa", "abaab", "ababa", "ababab"})
	checkBoundaryLanguage(t, "(?:xy){900,1000}", []string{strings.Repeat("xy", 900), strings.Repeat("xy", 1000)})
}

func checkBoundaryLanguage(t *testing.T, pattern string, words []string) {
	t.Helper()
	re, err := syntax.Parse(pattern, syntax.Perl)
	testutil.FailErr(t, "parse boundary language", err)
	b := keywordBoundaries(re)
	for width := 1; width <= keywordMinRunes; width++ {
		for _, suffix := range []bool{false, true} {
			set := map[string]bool{}
			for _, word := range words {
				runes := []rune(gconfig.FoldKeyword(word))
				n := min(len(runes), width)
				member := runes[:n]
				if suffix {
					member = runes[len(runes)-n:]
				}
				set[string(member)] = true
			}
			want := slices.Sorted(maps.Keys(set))
			if len(want) > keywordSetMaxMembers {
				want = nil
			}
			got := b.prefix[width]
			if suffix {
				got = b.suffix[width]
			}
			if !slices.Equal(got, want) {
				t.Fatalf("%q width %d suffix=%t: got %q, want %q", pattern, width, suffix, got, want)
			}
		}
	}
}

// A bounded class can complete a selective run on either side of an
// unbounded expression. Optional paths can supply the same third rune.
func TestBoundaryKeywordsCoverEveryGeneratingBranch(t *testing.T) {
	t.Parallel()
	alphabet := "abcdefghijklmnopq"
	for _, expr := range []string{"[" + alphabet + "]", "(?i:[" + alphabet + "])"} {
		for _, frame := range []string{".*pq%s.*", ".*%spq.*", "(?:long|pq)%s.*", ".*%s(?:pq|long)"} {
			pattern := strings.ReplaceAll(frame, "%s", expr)
			keywords := derivedKeywords(pattern)
			for _, c := range alphabet {
				for _, word := range []string{"pq", "long"} {
					body := strings.ReplaceAll(frame, ".*", "")
					body = strings.ReplaceAll(strings.ReplaceAll(body, "(?:long|pq)", word), "(?:pq|long)", word)
					body = strings.ReplaceAll(body, "%s", string(c))
					if !containsAnyKeyword(body, keywords) {
						t.Fatalf("%q derived %q, missing %q", pattern, keywords, body)
					}
				}
			}
		}
	}
	for _, optional := range []string{"x[a-z]+", "x[a-z]*", "x[a-z]{0,100}"} {
		pattern := ".*ab(?:" + optional + ")?x[0-9]+"
		if got := derivedKeywords(pattern); !slices.Equal(got, []string{"abx"}) {
			t.Fatalf("%q derived %q, want the common prefix", pattern, got)
		}
	}
}

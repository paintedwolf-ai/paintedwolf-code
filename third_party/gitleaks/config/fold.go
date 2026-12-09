package config

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// foldReplacer rewrites the non-ASCII lowercase runes that (?i) matches as an
// ASCII letter, such as U+017F for s. It runs after strings.ToLower, which
// already reaches ASCII for every other fold-orbit member.
var foldReplacer = newFoldReplacer()

func newFoldReplacer() *strings.Replacer {
	var pairs []string
	seen := map[rune]bool{}
	for letter := 'a'; letter <= 'z'; letter++ {
		for r := unicode.SimpleFold(letter); r != letter; r = unicode.SimpleFold(r) {
			lower := unicode.ToLower(r)
			if lower < utf8.RuneSelf || seen[lower] {
				continue
			}
			seen[lower] = true
			pairs = append(pairs, string(lower), string(letter))
		}
	}
	return strings.NewReplacer(pairs...)
}

// FoldKeyword normalizes keywords and the text searched for them so keyword
// search agrees with (?i) regex matching: each rune becomes the lowercase
// ASCII member of its simple fold orbit when one exists, and its
// unicode.ToLower otherwise.
func FoldKeyword(s string) string {
	return foldReplacer.Replace(strings.ToLower(s))
}

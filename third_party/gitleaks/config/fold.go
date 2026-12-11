package config

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// FoldKeyword normalizes literal queries and the text searched for them.
func FoldKeyword(s string) string {
	return strings.Map(FoldKeywordRune, s)
}

// AppendFoldedKeyword appends the same normalized bytes as FoldKeyword.
func AppendFoldedKeyword(dst, src []byte) []byte {
	for len(src) > 0 {
		r, size := utf8.DecodeRune(src)
		dst = utf8.AppendRune(dst, FoldKeywordRune(r))
		src = src[size:]
	}
	return dst
}

// FoldKeywordRune maps simple-fold and upper/lower/title equivalents to one
// representative. This lets one prefilter serve regex and literal matchers.
func FoldKeywordRune(r rune) rune {
	if r < utf8.RuneSelf {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}
	if folded, ok := keywordFoldTable()[r]; ok {
		return folded
	}
	return r
}

type caseClasses map[rune]rune

func (classes caseClasses) least(r rune) rune {
	if parent, ok := classes[r]; ok && parent != r {
		root := classes.least(parent)
		classes[r] = root
		return root
	}
	return r
}

func (classes caseClasses) join(a, b rune) {
	if a == b {
		return
	}
	a, b = classes.least(a), classes.least(b)
	if a != b {
		classes[max(a, b)] = min(a, b)
	}
}

var keywordFoldTable = sync.OnceValue(func() map[rune]rune {
	classes := caseClasses{}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		classes.join(r, unicode.SimpleFold(r))
	}
	for _, cr := range unicode.CaseRanges {
		for r := rune(cr.Lo); r <= rune(cr.Hi); r++ {
			classes.join(r, unicode.ToLower(r))
			classes.join(r, unicode.ToUpper(r))
			classes.join(r, unicode.ToTitle(r))
		}
	}
	table := make(map[rune]rune, len(classes))
	for r := range classes {
		least := classes.least(r)
		// The least member has minimum UTF-8 width. Prefer its lowercase
		// spelling when that preserves the bound on folded bytes.
		folded := unicode.ToLower(least)
		if utf8.RuneLen(folded) > utf8.RuneLen(least) {
			folded = least
		}
		table[r], table[least] = folded, folded
	}
	return table
})

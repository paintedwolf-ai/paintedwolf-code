// Package pathglobtest holds the one table of what a path pattern covers. The
// matcher and every sandbox translation of a pattern are tested against it.
package pathglobtest

import "slices"

// Cover is one pattern below a folder and one path it does or does not cover.
type Cover struct {
	Below, Pattern, Path string
	Want                 bool
}

// Covers is the table.
func Covers() []Cover { return slices.Clone(covers) }

var covers = []Cover{
	{"/", "/p/secret", "/p/secret", true},
	{"/", "/p/secret", "/p/secret/key", true},
	{"/", "/p/secret/", "/p/secret/deep/key", true},
	{"/", "/p/secret", "/p/secrets", false},
	{"/", "/p/secret", "/p", false},
	{"/", "/p/secret", "/q/p/secret", false},
	{"/", "/p/secret/**", "/p/secret/key", true},
	{"/", "/p/secret/**", "/p/secret", false},
	{"/", ".env", "/p/.env", true},
	{"/", ".env", "/p/deep/.env/below", true},
	{"/", ".env", "/p/x.env", false},
	{"/", "*.pem", "/p/a.pem", true},
	{"/", "*.pem", "/p/a.pem.txt", false},
	{"/", "*.pem", "/p/a\nb.pem", true},
	{"/", "/p/*.pem", "/p/deep/a.pem", false},
	{"/", "/p/**/*.pem", "/p/a.pem", true},
	{"/", "/p/**/*.pem", "/p/x/y/a.pem", true},
	{"/", "/p/**/*.pem", "/q/a.pem", false},
	{"/", "/p/**/k/**", "/p/k/a", true},
	{"/", "/p/**/k/**", "/p/k", false},
	{"/", "/p/**/k/**", "/p/k/k", true},
	{"/", "/p/?", "/p/a", true},
	{"/", "/p/?", "/p/ab", false},
	{"/", "/p/?", "/p/é", true},
	{"/", "/p/?", "/p/漢", true},
	{"/", "/p/?", "/p/😀", true},
	{"/", "/p/??", "/p/é", false},
	{"/", "/p/[a-c]x", "/p/bx", true},
	{"/", "/p/[a-c]x", "/p/dx", false},
	{"/", "/p/[!a-c]x", "/p/dx", true},
	{"/", "/p/[^a-c]x", "/p/bx", false},
	{"/", "/p/[!a]x", "/p/éx", true},
	{"/", "/p/[é漢]x", "/p/漢x", true},
	{"/", "/p/[é漢]x", "/p/èx", false},
	{"/", "/p/[à-ï]x", "/p/éx", true},
	{"/", "/p/[à-ï]x", "/p/ñx", false},
	{"/", "/p/[!à-ï]x", "/p/😀x", true},
	{"/", `/p/[\]\-]x`, "/p/]x", true},
	{"/", `/p/\*`, "/p/*", true},
	{"/", `/p/\*`, "/p/a", false},
	{"/", "/p/a+(b).{c}|$^", "/p/a+(b).{c}|$^", true},
	{"/", "/p/a.c", "/p/abc", false},
	{"/", "**", "/p", true},
	{"/", "*", "/p/a", true},
	{"/", "/p/e\u0301", "/p/\u00e9", true},
	{"/", "/p/\u00e9", "/p/e\u0301/key", true},
	{"/", "/p/[[]x", "/p/[x", true},
	{"/p", ".", "/p/a", true},
	{"/p", ".", "/q/a", false},
	{"/", "/p/[a", "/p/[a/key", true},
	{"/", "/p/[a", "/p/a", false},
	{"/", `/p/a\`, `/p/a\`, true},
	{"/", "/p//./a", "/p/a", true},
	{"/p", "../q/*.pem", "/q/a.pem", true},
	{"/p/[x]", "a*", "/p/[x]/deep/ab", true},
	{"/p/[x]", "a*", "/p/x/ab", false},
	{"/p/[x]", "src/a*", "/p/[x]/src/ab", true},
	{"/p/[x]", "src/a*", "/p/[x]/deep/src/ab", false},
	{"/p/**", "a", "/p/q/a", false},
}

// Wider reports a row that a macOS expression closes although the pattern does
// not cover it: the expression cannot tell one letter outside ASCII from two.
func Wider(row Cover) bool { return row == Cover{"/", "/p/??", "/p/é", false} }

// AnyCase is the table where names ignore case.
func AnyCase() []Cover { return slices.Clone(anyCase) }

var anyCase = []Cover{
	{"/", "/p/notes.txt", "/p/NOTES.txt", true},
	{"/", "/P/notes.txt", "/p/notes.txt/key", true},
	{"/", ".env", "/p/.ENV", true},
	{"/", "*.PEM", "/p/a.pem", true},
	{"/", "/p/é", "/p/É", true},
	{"/", "/p/ø", "/p/Ø", true},
	{"/", "/p/[a-c]x", "/p/BX", true},
	{"/", "/p/[^a-c]x", "/p/Bx", false},
	{"/", "/p/[^a-c]x", "/p/Dx", true},
	{"/", "/p/[A-C]x", "/p/dx", false},
	{"/", "/p/[A-c]x", "/p/dx", true},
	{"/", "/p/[A-c]x", "/p/Cx", true},
	{"/", "/p/[A-c]x", "/p/1x", false},
	{"/", "/p/[^A-c]x", "/p/zx", false},
	{"/", "/p/[^A-c]x", "/p/1x", true},
	{"/", "/p/[Z-a]x", "/p/zx", true},
	{"/", "/p/[Z-a]x", "/p/Ax", true},
	{"/", "/p/[Z-a]x", "/p/_x", true},
	{"/", "/p/[Z-a]x", "/p/bx", false},
	{"/", "/p/[^Z-a]x", "/p/Ax", false},
	{"/", "/p/[^Z-a]x", "/p/bx", true},
	{"/", "/p/*[Y-b]*.Key", "/p/one-y.KEY", true},
}

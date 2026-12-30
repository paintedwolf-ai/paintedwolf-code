package fspath

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var caseFolder = cases.Fold()

// FoldName returns the one spelling shared by every name that a file system
// without case treats as the same: letter case and the composed or decomposed
// form of a letter do not tell names apart there.
func FoldName(name string) string {
	for i := range len(name) {
		if name[i] >= utf8.RuneSelf {
			return norm.NFC.String(caseFolder.String(norm.NFC.String(name)))
		}
	}
	return strings.ToLower(name)
}

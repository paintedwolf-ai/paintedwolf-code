// Package vocabsets detects literal string sets that copy a declared
// vocabulary or duplicate a multi-member set across files.
package vocabsets

import (
	"path"
	"strings"
	"unicode"
)

// LiteralSet is one literal collection of two or more distinct string members
// extracted from production source or configuration.
type LiteralSet struct {
	File    string
	Line    int
	Lang    string
	Shape   string
	Members []string
}

// isGeneratedPath reports whether a repo-relative path is a generated file
// that acts as a projection of a declared source.
func isGeneratedPath(rel string) bool {
	base := path.Base(rel)
	if strings.Contains(base, ".generated.") || strings.HasSuffix(base, "_generated.go") {
		return true
	}
	if rel == "lycaon-den/src/api/types.ts" {
		return true
	}
	if strings.HasPrefix(rel, "lycaon/internal/db/sqlc/") {
		return true
	}
	return false
}

// isGeneratedGoHeader reports whether the leading comment marks generated Go.
func isGeneratedGoHeader(src string) bool {
	head := src
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.Contains(head, "Code generated") && strings.Contains(head, "DO NOT EDIT")
}

// isTestScriptPath reports whether a repo-relative Python path is a test file.
func isTestScriptPath(rel string) bool {
	if strings.Contains(rel, "/tests/") || strings.Contains(rel, "/verification_tests/") || strings.Contains(rel, "/testdata/") {
		return true
	}
	base := path.Base(rel)
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") || base == "conftest.py"
}

// isOperatorTokenSet reports whether every member consists purely of
// punctuation or symbol characters (no letters or digits), such as lexical
// comparison operators or bracket/comment delimiter tables.
func isOperatorTokenSet(members []string) bool {
	if len(members) == 0 {
		return false
	}
	for _, m := range members {
		for _, r := range m {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return false
			}
		}
	}
	return true
}

// isTestDenPath reports whether a repo-relative Den path is a test or fixture file.
func isTestDenPath(rel string) bool {
	if strings.HasPrefix(rel, "lycaon-den/src/test/") || strings.Contains(rel, "/__tests__/") || strings.Contains(rel, "/testdata/") {
		return true
	}
	base := path.Base(rel)
	return strings.Contains(base, ".test.") || strings.Contains(base, ".spec.")
}

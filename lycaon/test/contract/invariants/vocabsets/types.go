// Package vocabsets detects literal string sets that copy a declared
// vocabulary or duplicate a multi-member set across files.
package vocabsets

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

// LiteralSet is one literal collection of two or more distinct string members
// extracted from production source or configuration.
type LiteralSet struct {
	File     string
	Location string // exact schema path for configuration choices
	Line     int
	Lang     string
	Shape    string
	Members  []string
	// Domain identifies the vocabulary at the collection's use site. Empty
	// means unresolved. Such collections still participate in both checks.
	Domain     string
	TableValue string
	// Request is a direct request body destination, never inferred from field names.
	Request string
	// Exhaustive is a compiler-checked projection, verified against Domain.
	Exhaustive bool
	// Declaration names the typed catalog field that owns this exact sequence.
	Declaration string
	// NonSet records why the parsed use requires positional or record data.
	// Ambiguous collections stay in the selection.
	NonSet string
	// ValidatedPolicyCodes records that a Python literal collection is passed
	// directly to an unshadowed stock vocab_catalog.require_live_policy_codes call.
	ValidatedPolicyCodes bool
}

// site locates the collection under key.
func (s LiteralSet) site(key string) snib.InputSite {
	return snib.InputSite{File: s.File, Line: s.Line, Key: key}
}

// useKey identifies the collection's lexical use.
func (s LiteralSet) useKey() string {
	return participant(s.File, s.Location, s.Shape)
}

// setIssue is one located problem found while proving a relationship.
type setIssue struct {
	site snib.InputSite
	text string
}

func reportIssues(r *invariants.Run, issues []setIssue) {
	for _, issue := range issues {
		r.ReportInput(issue.site, "%s", issue.text)
	}
}

// isGeneratedPath reports whether a repo-relative path is a generated file
// that acts as a projection of a declared source.
func isGeneratedPath(rel string) bool {
	base := path.Base(rel)
	return strings.Contains(base, ".generated.") || strings.HasSuffix(base, "_generated.go") || rel == "lycaon-den/src/api/types.ts"
}

// isTestScriptPath reports whether a repo-relative Python path is a test file.
func isTestScriptPath(rel string) bool {
	if strings.Contains(rel, "/tests/") || strings.Contains(rel, "/verification_tests/") || strings.Contains(rel, "/testdata/") {
		return true
	}
	base := path.Base(rel)
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") || base == "conftest.py"
}

// lexicalSyntaxTokens is the closed set of comparison/logical/bitwise
// operators, bracket delimiters, and comment markers that appear in parser
// token tables rather than domain vocabularies.
var lexicalSyntaxTokens = map[string]bool{
	"==": true, "!=": true, "===": true, "!==": true,
	"<": true, "<=": true, ">": true, ">=": true,
	"&&": true, "||": true, "!": true,
	"&": true, "|": true, "^": true, "~": true, "<<": true, ">>": true,
	"(": true, ")": true, "[": true, "]": true, "{": true, "}": true,
	"//": true, "///": true, "//!": true, "/*": true, "/**": true, "*/": true,
	"#": true, "--": true, "*": true, `"""`: true, `'''`: true,
}

// isOperatorTokenSet reports whether every member belongs to the closed set of
// lexical operators, bracket delimiters, and comment markers.
func isOperatorTokenSet(members []string) bool {
	if len(members) == 0 {
		return false
	}
	for _, m := range members {
		if !lexicalSyntaxTokens[m] {
			return false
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

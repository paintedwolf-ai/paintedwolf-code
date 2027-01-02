// Package pathglob defines the repo-relative glob vocabulary shared by task
// scopes, sandbox profiles, workspace snapshots, and overlay promotion.
// Spaces are part of file names. Callers clean authored patterns at input.
package pathglob

import (
	"path/filepath"
	"strings"
)

type compiledRule struct {
	matchAll bool
	segments []string
}

func (r compiledRule) match(cand Candidate) bool {
	if r.matchAll {
		return true
	}
	return matchSegments(r.segments, cand.segments)
}

// RuleSet holds an immutable list of pre-split, POSIX-translated glob rules.
type RuleSet struct {
	rules []compiledRule
}

// Candidate holds the slash-normalized segments of one candidate path.
type Candidate struct {
	segments []string
}

// Compile prepares an immutable rule set sharing the scalar segment matcher.
func Compile(patterns []string) RuleSet {
	if len(patterns) == 0 {
		return RuleSet{}
	}
	rules := make([]compiledRule, 0, len(patterns))
	for _, raw := range patterns {
		if rule, ok := compilePattern(raw); ok {
			rules = append(rules, rule)
		}
	}
	return RuleSet{rules: rules}
}

func compilePattern(raw string) (compiledRule, bool) {
	pattern := filepath.ToSlash(raw)
	if pattern == "" {
		return compiledRule{}, false
	}
	if pattern == "**" {
		return compiledRule{matchAll: true}, true
	}
	segments := strings.Split(pattern, "/")
	for i, seg := range segments {
		if seg != "**" {
			segments[i] = translatePOSIXClass(seg)
		}
	}
	return compiledRule{segments: segments}, true
}

// PrepareCandidate normalizes and splits relPath once for evaluation across rule sets.
func PrepareCandidate(relPath string) Candidate {
	relPath = filepath.ToSlash(relPath)
	if relPath == "" {
		return Candidate{}
	}
	return Candidate{segments: strings.Split(relPath, "/")}
}

// MatchCandidate reports whether cand matches any rule in s.
func (s RuleSet) MatchCandidate(cand Candidate) bool {
	for i := range s.rules {
		if s.rules[i].match(cand) {
			return true
		}
	}
	return false
}

// Match reports whether relPath matches pattern. Patterns use slash-separated
// POSIX segments; ** matches zero or more segments, except a trailing ** must
// consume at least one segment.
func Match(pattern, relPath string) bool {
	rule, ok := compilePattern(pattern)
	if !ok {
		return false
	}
	return rule.match(PrepareCandidate(relPath))
}

// Covers matches a scope pattern against a recorded name, including any
// surrounding spaces. A non-glob path also covers its descendants.
func Covers(pattern, relPath string) bool {
	relPath = NormalizeRel(relPath)
	if relPath == "" {
		return false
	}
	if pattern == "." || filepath.ToSlash(pattern) == "./" {
		return true
	}
	pattern = NormalizeRel(pattern)
	if pattern == "" {
		return false
	}
	if strings.ContainsAny(pattern, "*?[") {
		return Match(pattern, relPath)
	}
	return relPath == pattern || strings.HasPrefix(relPath, pattern+"/")
}

// NormalizeRel returns a clean slash-form relative path. Paths that are empty,
// name the root, or escape it return empty.
func NormalizeRel(value string) string {
	value = filepath.ToSlash(value)
	value = strings.TrimPrefix(value, "./")
	value = strings.Trim(value, "/")
	if value == "" || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return ""
	}
	return value
}

// EscapeLiteral returns a portable glob pattern that matches only relPath
// literally across POSIX and Windows filepath.Match semantics. It uses bracket
// character classes rather than backslashes because matching applies
// filepath.ToSlash and Windows filepath.Match does not treat backslash as an
// escape. Backslashes and empty segments cannot be represented.
func EscapeLiteral(relPath string) (string, bool) {
	if relPath == "" {
		return "", false
	}
	if strings.ContainsRune(relPath, '\\') ||
		strings.HasPrefix(relPath, "/") ||
		strings.HasSuffix(relPath, "/") ||
		strings.Contains(relPath, "//") {
		return "", false
	}
	var out strings.Builder
	out.Grow(len(relPath))
	for i := 0; i < len(relPath); i++ {
		switch relPath[i] {
		case '[', '*', '?':
			out.WriteByte('[')
			out.WriteByte(relPath[i])
			out.WriteByte(']')
		default:
			out.WriteByte(relPath[i])
		}
	}
	return out.String(), true
}

func matchSegments(pattern, path []string) bool {
	if len(pattern) == 0 {
		return len(path) == 0
	}
	segment := pattern[0]
	if segment == "**" {
		if len(pattern) == 1 {
			return len(path) >= 1
		}
		for consumed := 0; consumed <= len(path); consumed++ {
			if matchSegments(pattern[1:], path[consumed:]) {
				return true
			}
		}
		return false
	}
	if len(path) == 0 {
		return false
	}
	ok, err := filepath.Match(segment, path[0])
	return err == nil && ok && matchSegments(pattern[1:], path[1:])
}

func translatePOSIXClass(pattern string) string {
	if !strings.ContainsRune(pattern, '[') {
		return pattern
	}
	var out strings.Builder
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			out.WriteByte(pattern[i])
			i++
			out.WriteByte(pattern[i])
			continue
		}
		out.WriteByte(pattern[i])
		if pattern[i] == '[' && i+1 < len(pattern) && pattern[i+1] == '!' {
			i++
			out.WriteByte('^')
		}
	}
	return out.String()
}

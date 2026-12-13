package search

import (
	"errors"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/pattern"
)

const (
	maxRgGlobBraceDepth   = 8
	maxRgGlobAlternatives = 64
)

type rgGlob struct {
	exclude bool
	alts    []rgGlobAlt
}

type rgGlobAlt struct {
	anchored bool
	dirOnly  bool
	glob     *regexp.Regexp
}

type rgGlobMatch int

const (
	rgGlobNone rgGlobMatch = iota
	rgGlobWhitelist
	rgGlobIgnore
)

func (g rgGlob) matches(e entry, rel string) bool {
	for _, alt := range g.alts {
		if alt.dirOnly && !e.dir() {
			continue
		}
		subject := e.name
		if alt.anchored {
			subject = rel
		}
		if alt.glob.MatchString(subject) {
			return true
		}
	}
	return false
}

func (s *selection) compileRgGlob(raw string, ignoreCase bool) rgGlob {
	g := rgGlob{exclude: strings.HasPrefix(raw, "!")}
	pat := strings.TrimPrefix(raw, "!")
	expanded, err := expandRgGlobBraces(pat, 0)
	if err != nil {
		if s.err == nil {
			s.err = s.inv.usage(raw, "a valid shell glob ("+err.Error()+")")
		}
		return g
	}
	mode := pattern.Filenames | pattern.GlobLeadingDot
	if ignoreCase {
		mode |= pattern.NoGlobCase
	}
	g.alts = make([]rgGlobAlt, 0, len(expanded))
	for _, alt := range expanded {
		dirOnly := strings.HasSuffix(alt, "/")
		trimmed := strings.TrimSuffix(alt, "/")
		anchored := strings.Contains(trimmed, "/")
		re := s.compileReported(raw, strings.TrimPrefix(trimmed, "/"), mode)
		g.alts = append(g.alts, rgGlobAlt{anchored: anchored, dirOnly: dirOnly, glob: re})
	}
	return g
}

// expandRgGlobBraces expands ripgrep/globset {a,b} brace alternatives with
// bounded depth and cardinality, respecting backslash escapes and [...] classes.
func expandRgGlobBraces(pat string, depth int) ([]string, error) {
	openIdx, closeIdx, parts, err := findFirstBraceGroup(pat)
	if err != nil {
		return nil, err
	}
	if openIdx < 0 {
		return []string{pat}, nil
	}
	if depth+1 > maxRgGlobBraceDepth {
		return nil, errors.New("brace nesting exceeds bound")
	}
	prefix := pat[:openIdx]
	suffixes, err := expandRgGlobBraces(pat[closeIdx+1:], depth)
	if err != nil {
		return nil, err
	}
	filtered := filterBraceParts(parts)
	var out []string
	for _, part := range filtered {
		inner, err := expandRgGlobBraces(part, depth+1)
		if err != nil {
			return nil, err
		}
		for _, mid := range inner {
			for _, suf := range suffixes {
				if len(out) >= maxRgGlobAlternatives {
					return nil, errors.New("brace alternatives exceed bound")
				}
				out = append(out, prefix+mid+suf)
			}
		}
	}
	return out, nil
}

// filterBraceParts mirrors ripgrep's globset rule: drop empty alternatives when
// at least one non-empty alternative exists; preserve a single empty string
// when all alternatives are empty (e.g. "{}" or "{,}").
func filterBraceParts(parts []string) []string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) > 0 {
		return nonEmpty
	}
	return []string{""}
}

func findFirstBraceGroup(pat string) (openIdx, closeIdx int, parts []string, err error) {
	openIdx, closeIdx = -1, -1
	inClass := false
	classStart := -1
	nest := 0
	partStart := 0
	for i := 0; i < len(pat); i++ {
		ch := pat[i]
		if ch == '\\' && i+1 < len(pat) {
			i++
			continue
		}
		if inClass {
			if ch == ']' && i > classStart+1 && !(i == classStart+2 && (pat[classStart+1] == '!' || pat[classStart+1] == '^')) {
				inClass = false
			}
			continue
		}
		switch ch {
		case '[':
			inClass = true
			classStart = i
		case '{':
			if nest == 0 {
				openIdx = i
				partStart = i + 1
			}
			nest++
		case ',':
			if nest == 1 {
				parts = append(parts, pat[partStart:i])
				partStart = i + 1
			}
		case '}':
			if nest == 0 {
				return -1, -1, nil, errors.New("unopened alternate group; missing '{'")
			}
			nest--
			if nest == 0 {
				parts = append(parts, pat[partStart:i])
				closeIdx = i
				return openIdx, closeIdx, parts, nil
			}
		}
	}
	if inClass {
		return -1, -1, nil, errors.New("unclosed character class; missing ']'")
	}
	if nest > 0 {
		return -1, -1, nil, errors.New("unclosed alternate group; missing '}'")
	}
	return -1, -1, nil, nil
}

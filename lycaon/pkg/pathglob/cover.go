package pathglob

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// Cover matches the places a pattern names below a folder, and everything
// below each of them. A pattern without "/" names an entry at any depth. A name
// that cannot be read as a pattern stands for itself. Two spellings of one
// accented letter count as the same.
type Cover struct {
	segments []coverSegment
}

type coverSegment struct {
	text    string
	literal bool
	// anyCase takes upper and lower case as one letter.
	anyCase bool
}

// Progress is how far a path has come through a Cover. Two places with equal
// progress have the same names covered below them.
type Progress struct {
	// Covered reports that the path is covered, and so everything below it.
	Covered bool
	// open marks, one byte per segment, where the pattern can go on.
	open string
}

// Open reports whether a place below the path can still be covered.
func (p Progress) Open() bool { return p.Covered || strings.ContainsRune(p.open, '1') }

// NewCover compiles pattern as it applies below the absolute folder below.
func NewCover(below, pattern string) (Cover, error) {
	pattern = norm.NFC.String(pattern)
	var c Cover
	for _, name := range names(below) {
		c.segments = append(c.segments, coverSegment{text: name, literal: true})
	}
	pattern = strings.TrimSuffix(pattern, "/")
	if pattern == "" {
		return Cover{}, fmt.Errorf("path pattern is empty")
	}
	if !strings.Contains(pattern, "/") && pattern != "**" && pattern != "." && pattern != ".." {
		c.segments = append(c.segments, coverSegment{text: "**"})
	}
	for _, text := range strings.Split(strings.TrimPrefix(pattern, "/"), "/") {
		switch text {
		case "", ".":
			continue
		case "..":
			c.segments = c.segments[:max(len(c.segments)-1, 0)]
			continue
		case "**":
			c.segments = append(c.segments, coverSegment{text: text})
			continue
		}
		translated := translatePOSIXClass(text)
		if _, err := filepath.Match(translated, ""); err != nil {
			c.segments = append(c.segments, coverSegment{text: text, literal: true})
		} else {
			c.segments = append(c.segments, coverSegment{text: translated})
		}
	}
	if len(c.segments) == 0 {
		return Cover{}, fmt.Errorf("path pattern %q names no place", pattern)
	}
	return c, nil
}

// IgnoringCase is c where names that differ only in upper and lower case are one.
func (c Cover) IgnoringCase() Cover {
	c.segments = slices.Clone(c.segments)
	for i := range c.segments {
		c.segments[i].anyCase = true
	}
	return c
}

// Exact is the one place the pattern names, or "" when it can name several.
func (c Cover) Exact() string {
	var path strings.Builder
	for _, segment := range c.segments {
		if !segment.literal && strings.ContainsAny(segment.text, `*?[\`) {
			return ""
		}
		path.WriteString("/" + segment.text)
	}
	return path.String()
}

// At follows an absolute path.
func (c Cover) At(path string) Progress {
	open := make([]byte, len(c.segments))
	for i := range open {
		open[i] = '0'
	}
	c.reach(open, 0)
	for _, name := range names(path) {
		next := make([]byte, len(open))
		for i := range next {
			next[i] = '0'
		}
		for i, segment := range c.segments {
			if open[i] != '1' {
				continue
			}
			deep := segment.text == "**" && !segment.literal
			if !deep && !segment.matches(name) {
				continue
			}
			if i == len(c.segments)-1 {
				return Progress{Covered: true}
			}
			if deep {
				c.reach(next, i)
			} else {
				c.reach(next, i+1)
			}
		}
		open = next
	}
	return Progress{open: string(open)}
}

// literalName escapes what a pattern reads as its own.
var literalName = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`)

// Literal is name as a pattern that matches only itself.
func Literal(name string) string { return literalName.Replace(name) }

// Below gives the patterns that cover, below a folder standing in for from,
// what c covers below from. It reports true when c covers from itself.
func (c Cover) Below(from string) ([]string, bool) {
	at := c.At(from)
	if at.Covered {
		return nil, true
	}
	var out []string
	for i, mark := range at.open {
		if mark != '1' {
			continue
		}
		var pattern strings.Builder
		for _, segment := range c.segments[i:] {
			text := segment.text
			if segment.literal {
				text = literalName.Replace(text)
			}
			pattern.WriteString("/" + text)
		}
		out = append(out, pattern.String())
	}
	return out, false
}

// Covers reports whether path or a folder above it matches.
func (c Cover) Covers(path string) bool { return c.At(path).Covered }

// reach marks segment i, and the one after a ** that may match no name.
func (c Cover) reach(open []byte, i int) {
	for ; i < len(c.segments); i++ {
		open[i] = '1'
		if c.segments[i].literal || c.segments[i].text != "**" || i == len(c.segments)-1 {
			return
		}
	}
}

func (s coverSegment) matches(name string) bool {
	if s.literal {
		return s.text == name || s.anyCase && strings.EqualFold(s.text, name)
	}
	if s.anyCase && strings.Contains(s.text, "[^") {
		// An excluded letter is excluded in both cases.
		return matchesPattern(strings.ToLower(s.text), strings.ToLower(name))
	}
	return matchesPattern(s.text, name) || s.anyCase && matchesPattern(strings.ToLower(s.text), strings.ToLower(name))
}

func matchesPattern(pattern, name string) bool {
	ok, err := filepath.Match(pattern, name)
	return err == nil && ok
}

func names(path string) []string {
	path = strings.Trim(norm.NFC.String(filepath.ToSlash(path)), "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

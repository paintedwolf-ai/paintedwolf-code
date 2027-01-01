package pathglob

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Cover matches the places a pattern names below a folder, and everything
// below each of them. A pattern without "/" names an entry at any depth.
type Cover struct {
	segments []coverSegment
}

type coverSegment struct {
	text    string
	literal bool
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
	var c Cover
	for _, name := range names(below) {
		c.segments = append(c.segments, coverSegment{text: name, literal: true})
	}
	pattern = strings.TrimSuffix(pattern, "/")
	if pattern == "" {
		return Cover{}, fmt.Errorf("path pattern is empty")
	}
	if !strings.Contains(pattern, "/") && pattern != "**" {
		c.segments = append(c.segments, coverSegment{text: "**"})
	}
	for _, text := range strings.Split(strings.TrimPrefix(pattern, "/"), "/") {
		if text != "**" {
			text = translatePOSIXClass(text)
			if _, err := filepath.Match(text, ""); err != nil || text == "" {
				return Cover{}, fmt.Errorf("path pattern %q cannot be read", pattern)
			}
		}
		c.segments = append(c.segments, coverSegment{text: text})
	}
	return c, nil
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
		return s.text == name
	}
	ok, err := filepath.Match(s.text, name)
	return err == nil && ok
}

func names(path string) []string {
	path = strings.Trim(filepath.ToSlash(path), "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

package pathglob

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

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
	written := pattern
	var c Cover
	for _, name := range names(below) {
		c.segments = append(c.segments, coverSegment{text: name, literal: true})
	}
	pattern = strings.TrimSuffix(pattern, "/")
	if pattern == "" {
		return Cover{}, namesNoPlace(written)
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
		return Cover{}, namesNoPlace(written)
	}
	return c, nil
}

func namesNoPlace(pattern string) error {
	return fmt.Errorf("%q names no file or folder", pattern)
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

// Anywhere reports that the pattern counts from no place: what it names can lie
// in any folder.
func (c Cover) Anywhere() bool {
	return len(c.segments) > 0 && c.segments[0].text == "**" && !c.segments[0].literal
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
	return matchesPattern(s.text, name, s.anyCase)
}

// matchesPattern reports whether the whole name matches a pattern that NewCover
// found readable.
func matchesPattern(pattern, name string, anyCase bool) bool {
	// After a "*" is where to go on when the letters behind it do not match.
	var afterStar, tail string
	starred := false
	for {
		if strings.HasPrefix(pattern, "*") {
			pattern = pattern[1:]
			starred, afterStar, tail = true, pattern, name
			continue
		}
		if pattern == "" && name == "" {
			return true
		}
		if pattern != "" && name != "" {
			letter, size := utf8.DecodeRuneInString(name)
			if rest, ok := matchesLetter(pattern, letter, anyCase); ok {
				pattern, name = rest, name[size:]
				continue
			}
		}
		if !starred || tail == "" {
			return false
		}
		_, size := utf8.DecodeRuneInString(tail)
		tail = tail[size:]
		pattern, name = afterStar, tail
	}
}

// matchesLetter compares letter with the first piece of pattern, which is no
// "*", and returns the pattern after that piece.
func matchesLetter(pattern string, letter rune, anyCase bool) (string, bool) {
	switch pattern[0] {
	case '?':
		return pattern[1:], true
	case '[':
		class, rest := readClass(pattern[1:])
		return rest, class.takes(letter, anyCase) != class.negated
	}
	want, rest := readLetter(pattern)
	return rest, want == letter || anyCase && slices.Contains(otherCases(letter), want)
}

// letterClass is a "[...]" of a pattern.
type letterClass struct {
	negated bool
	// ranges are the first and last letter of each range as it is written.
	ranges [][2]rune
}

// takes reports whether a range has the letter, in either case with anyCase.
func (c letterClass) takes(letter rune, anyCase bool) bool {
	letters := []rune{letter}
	if anyCase {
		letters = append(letters, otherCases(letter)...)
	}
	return slices.ContainsFunc(c.ranges, func(r [2]rune) bool {
		return slices.ContainsFunc(letters, func(letter rune) bool { return r[0] <= letter && letter <= r[1] })
	})
}

// otherCases are the letters that differ from letter only in case.
func otherCases(letter rune) []rune {
	var out []rune
	for other := unicode.SimpleFold(letter); other != letter; other = unicode.SimpleFold(other) {
		out = append(out, other)
	}
	return out
}

// readClass reads a class after its "[" and returns what follows it.
func readClass(text string) (letterClass, string) {
	class := letterClass{negated: strings.HasPrefix(text, "^")}
	text = strings.TrimPrefix(text, "^")
	for first := true; text != "" && (first || text[0] != ']'); first = false {
		var low, high rune
		low, text = readLetter(text)
		high = low
		if len(text) > 1 && text[0] == '-' {
			high, text = readLetter(text[1:])
		}
		class.ranges = append(class.ranges, [2]rune{low, high})
	}
	return class, strings.TrimPrefix(text, "]")
}

// readLetter reads one letter, which a backslash can precede.
func readLetter(text string) (rune, string) {
	if text[0] == '\\' && len(text) > 1 {
		text = text[1:]
	}
	letter, size := utf8.DecodeRuneInString(text)
	return letter, text[size:]
}

func names(path string) []string {
	path = strings.Trim(norm.NFC.String(filepath.ToSlash(path)), "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

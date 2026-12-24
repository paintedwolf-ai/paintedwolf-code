package pathglob

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// NamesFile reports whether a rule about files names path: by the whole path,
// or by its base name for a pattern of one segment. "*" names every file.
func NamesFile(pattern, path string) bool {
	if strings.TrimSpace(pattern) == "*" {
		return true
	}
	return Match(pattern, path) || Match(pattern, filepath.Base(path))
}

// Below restates a file rule for the files under dir: NamesFile(pattern, path)
// holds for a path under dir exactly when one returned pattern matches the
// path relative to dir. No patterns means that the rule names none of them.
func Below(pattern, dir string) []string {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	if pattern == "" {
		return nil
	}
	if pattern == "*" || pattern == "**" {
		return []string{"**"}
	}
	out := Under(pattern, dir)
	// A base name is one segment, so only a pattern that needs one can name it.
	name := strings.Split(pattern, "/")
	for len(name) > 1 && name[0] == "**" {
		name = name[1:]
	}
	if len(name) == 1 {
		if name[0] == "**" {
			return []string{"**"}
		}
		if anywhere := "**/" + name[0]; !slices.Contains(out, anywhere) {
			out = append(out, anywhere)
		}
	}
	return out
}

// Under returns the patterns that say, for the paths below dir, what pattern
// says about them: Match(pattern, dir/rel) holds exactly when one of them
// matches rel.
func Under(pattern, dir string) []string {
	var out []string
	for _, rest := range consume(strings.Split(pattern, "/"), strings.Split(filepath.ToSlash(filepath.Clean(dir)), "/")) {
		if joined := strings.Join(rest, "/"); joined != "" && !slices.Contains(out, joined) {
			out = append(out, joined)
		}
	}
	return out
}

// consume returns what remains of pattern after matching every segment of dir.
func consume(pattern, dir []string) [][]string {
	if len(dir) == 0 {
		return [][]string{pattern}
	}
	if len(pattern) == 0 {
		return nil
	}
	if pattern[0] == "**" {
		rest := consume(pattern, dir[1:])
		if len(pattern) > 1 {
			rest = append(rest, consume(pattern[1:], dir)...)
		}
		return rest
	}
	if ok, err := filepath.Match(translatePOSIXClass(pattern[0]), dir[0]); err != nil || !ok {
		return nil
	}
	return consume(pattern[1:], dir[1:])
}

// Folders returns the patterns of the folders a relative pattern spells out on
// the way to its files. Moving or replacing one would change which files the
// pattern names.
func Folders(pattern string) []string {
	segments := strings.Split(pattern, "/")
	var out []string
	for i := range len(segments) - 1 {
		if segments[i] != "**" {
			out = append(out, strings.Join(segments[:i+1], "/"))
		}
	}
	return out
}

// ErrInexpressible reports a pattern that Match understands and that no
// portable regular expression states.
var ErrInexpressible = errors.New("pathglob: pattern has no portable expression")

// Expression renders a relative pattern as an anchored regular expression over
// the paths it matches below dir. A malformed pattern matches nothing and
// returns filepath.ErrBadPattern.
func Expression(pattern, dir string) (string, error) {
	var b strings.Builder
	b.WriteString("^" + regexp.QuoteMeta(strings.TrimSuffix(filepath.ToSlash(dir), "/")))
	segments := strings.Split(pattern, "/")
	for i, segment := range segments {
		switch {
		case segment == "**" && i == len(segments)-1:
			b.WriteString("/.+")
		case segment == "**":
			b.WriteString("(/[^/]+)*")
		default:
			expression, err := segmentExpression(translatePOSIXClass(segment))
			if err != nil {
				return "", err
			}
			b.WriteString("/" + expression)
		}
	}
	return b.String() + "$", nil
}

// Some systems compare a path byte by byte with accents taken apart, so a
// character is what follows its base up to the next plain one. A run of
// characters outside ASCII then counts as one, which only adds files.
const (
	marks        = "[^ -~]"
	oneCharacter = "[^/]" + marks + "*"
	// maxListedCharacters bounds the characters outside ASCII that one class
	// lists by name, as no byte range states them.
	maxListedCharacters = 32
)

// segmentExpression renders one filepath.Match segment.
func segmentExpression(segment string) (string, error) {
	if _, err := filepath.Match(segment, "x"); err != nil {
		return "", err
	}
	var b strings.Builder
	runes := []rune(segment)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '*':
			b.WriteString("[^/]*")
		case '?':
			b.WriteString(oneCharacter)
		case '[':
			class, end, err := classExpression(runes, i)
			if err != nil {
				return "", err
			}
			b.WriteString(class)
			i = end
		case '\\':
			i++
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		}
	}
	return b.String(), nil
}

// classExpression renders the class that opens at start and returns the index
// of its closing bracket. Expression dialects disagree about escapes inside a
// class, so characters that need one are written outside it, as are those
// outside ASCII.
func classExpression(runes []rune, start int) (string, int, error) {
	i, negated := start+1, false
	if runes[i] == '^' {
		negated = true
		i++
	}
	char := func() rune {
		if runes[i] == '\\' {
			i++
		}
		i++
		return runes[i-1]
	}
	var class strings.Builder
	var alternatives []string
	add := func(low, high rune) {
		switch {
		case low > high:
		case low == high && strings.ContainsRune(`]\^-`, low):
			alternatives = append(alternatives, regexp.QuoteMeta(string(low)))
		case low == high:
			class.WriteRune(low)
		default:
			class.WriteString(string(low) + "-" + string(high))
		}
	}
	listed := 0
	for first := true; first || runes[i] != ']'; first = false {
		low := char()
		high := low
		if runes[i] == '-' {
			i++
			high = char()
		}
		if low != high && (strings.ContainsRune(`]\^-`, low) || strings.ContainsRune(`]\^-`, high)) {
			return "", 0, ErrInexpressible
		}
		if outside := max(low, utf8.RuneSelf); outside <= high {
			if listed += int(high-outside) + 1; listed > maxListedCharacters {
				return "", 0, ErrInexpressible
			}
			for r := outside; r <= high; r++ {
				alternatives = append(alternatives, string(r))
			}
			high = min(high, '~')
		}
		// A path segment holds no separator, so a range never matches one.
		if low <= '/' && '/' <= high {
			add(low, '/'-1)
			add('/'+1, high)
			continue
		}
		add(low, high)
	}
	if negated {
		if len(alternatives) > 0 {
			return "", 0, ErrInexpressible
		}
		return "([^/" + class.String() + "]" + marks + "*|[^/]" + marks + "+)", i, nil
	}
	if class.Len() > 0 {
		alternatives = append(alternatives, "["+class.String()+"]")
	}
	if len(alternatives) == 0 {
		return "", 0, ErrInexpressible
	}
	return "(" + strings.Join(alternatives, "|") + ")", i, nil
}

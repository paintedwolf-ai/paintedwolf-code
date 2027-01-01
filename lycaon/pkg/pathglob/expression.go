package pathglob

import (
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// The macOS sandbox matches expressions against the bytes of a path with its
// accented letters taken apart, and has no way to tell where a letter outside
// ASCII starts. These two stand for one letter there.
const (
	laterBytes = "[^ -~]"
	anyLetter  = "[^/]" + laterBytes + "*"
)

// maxListedLetters bounds the letters of a range that an expression lists.
const maxListedLetters = 64

// Expression is c, ignoring case, for the macOS sandbox, which ignores it too. It matches every path c covers. Where a
// "?" or a "[...]" meets a letter outside ASCII, it also matches the names in
// which more such letters follow.
func (c Cover) Expression() string {
	var out strings.Builder
	out.WriteByte('^')
	for i, segment := range c.segments {
		switch {
		case segment.literal:
			out.WriteString("/" + quoteExpression(segment.text))
		case segment.text != "**":
			out.WriteString("/" + segmentExpression(segment.text))
		case i == len(c.segments)-1:
			out.WriteString("(/[^/]+)+")
		default:
			out.WriteString("(/[^/]+)*")
		}
	}
	return out.String() + "(/|$)"
}

// Folders are the folders on the way to everything c covers, outermost first.
// Moving one of them moves what is covered out of the pattern.
func (c Cover) Folders() []string {
	var out []string
	path := ""
	for _, segment := range c.segments[:len(c.segments)-1] {
		if !segment.literal && strings.ContainsAny(segment.text, `*?[\`) {
			break
		}
		path += "/" + segment.text
		out = append(out, path)
	}
	return out
}

func quoteExpression(name string) string {
	var out strings.Builder
	for _, letter := range norm.NFD.String(name) {
		switch {
		case letter > '~' || letter < ' ' || strings.ContainsRune(" _/-:@%,;=~&'\"<>#!`", letter) || isPlainLetter(letter):
			out.WriteRune(letter)
		case strings.ContainsRune(`^\[]`, letter):
			out.WriteString(`\` + string(letter))
		default:
			out.WriteString("[" + string(letter) + "]")
		}
	}
	return out.String()
}

func isPlainLetter(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

func segmentExpression(text string) string {
	var out strings.Builder
	for len(text) > 0 {
		switch text[0] {
		case '*':
			out.WriteString("[^/]*")
			text = text[1:]
		case '?':
			out.WriteString(anyLetter)
			text = text[1:]
		case '[':
			var class string
			class, text = classExpression(text[1:])
			out.WriteString(class)
		default:
			if text[0] == '\\' && len(text) > 1 {
				text = text[1:]
			}
			_, size := utf8.DecodeRuneInString(text)
			out.WriteString(quoteExpression(text[:size]))
			text = text[size:]
		}
	}
	return out.String()
}

// classExpression reads a class after its "[", which NewCover found readable,
// and returns what follows it.
func classExpression(text string) (string, string) {
	negated := strings.HasPrefix(text, "^")
	text = strings.TrimPrefix(text, "^")
	next := func() rune {
		if text[0] == '\\' && len(text) > 1 {
			text = text[1:]
		}
		letter, size := utf8.DecodeRuneInString(text)
		text = text[size:]
		return letter
	}
	var ascii [utf8.RuneSelf]bool
	var listed []string
	unlisted := false
	for first := true; len(text) > 0 && (first || text[0] != ']'); first = false {
		low := next()
		high := low
		if strings.HasPrefix(text, "-") {
			text = text[1:]
			high = next()
		}
		for letter := low; letter <= min(high, utf8.RuneSelf-1); letter++ {
			ascii[letter] = true
		}
		low = max(low, utf8.RuneSelf)
		if high-low >= maxListedLetters || len(listed) >= maxListedLetters {
			unlisted = unlisted || high >= low
			continue
		}
		for letter := low; letter <= high; letter++ {
			listed = append(listed, quoteExpression(string(letter)))
		}
	}
	text = strings.TrimPrefix(text, "]")
	if negated {
		for letter := 'a'; letter <= 'z'; letter++ {
			upper := letter - 'a' + 'A'
			excluded := ascii[letter] || ascii[upper]
			ascii[letter], ascii[upper] = excluded, excluded
		}
		// A letter outside ASCII can start with an ASCII one.
		excluded := asciiChoices(ascii)
		for i := range ascii {
			ascii[i] = !ascii[i] && i != 0 && i != '/'
		}
		out := "((" + strings.Join(asciiChoices(ascii), "|") + ")" + laterBytes + "*|" + laterBytes + "+"
		if len(excluded) > 0 {
			out += "|(" + strings.Join(excluded, "|") + ")" + laterBytes + "+"
		}
		return out + ")", text
	}
	choices := append(asciiChoices(ascii), listed...)
	if unlisted {
		choices = append(choices, laterBytes+"+", "[A-Za-z]"+laterBytes+"+")
	}
	return "(" + strings.Join(choices, "|") + ")", text
}

// asciiChoices are the letters in set, those in a row as a range.
func asciiChoices(set [utf8.RuneSelf]bool) []string {
	var out []string
	for i := 0; i < len(set); i++ {
		if !set[i] {
			continue
		}
		last := i
		for last+1 < len(set) && set[last+1] && rangeKind(rune(last+1)) == rangeKind(rune(i)) && rangeKind(rune(i)) != 0 {
			last++
		}
		if last > i {
			out = append(out, "["+string(rune(i))+"-"+string(rune(last))+"]")
		} else {
			out = append(out, quoteExpression(string(rune(i))))
		}
		i = last
	}
	return slices.Compact(out)
}

// rangeKind names the run of letters a range can stay within; 0 is none.
func rangeKind(r rune) int {
	switch {
	case r > 0 && r < ' ':
		return 1
	case r >= '0' && r <= '9':
		return 2
	case r >= 'A' && r <= 'Z':
		return 3
	case r >= 'a' && r <= 'z':
		return 4
	}
	return 0
}

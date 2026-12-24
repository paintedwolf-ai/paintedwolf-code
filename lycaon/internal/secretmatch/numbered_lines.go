package secretmatch

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// lineNumber is the number a file-reading tool puts before a line, in plain
// text or inside a JSON string.
var lineNumber = regexp.MustCompile(`(?:^|\n|\\n|")( *(\d{1,9})(?:: ?|\||\t|\\t))`)

// numberedMatches finds the secrets that span consecutively numbered lines,
// where the numbers part their bytes. Each line becomes a match of its own, so
// the numbers stay.
func (m *Matcher) numberedMatches(ctx context.Context, s string) []Match {
	numbers := numberedRuns(s)
	if len(numbers) == 0 {
		return nil
	}
	var plain strings.Builder
	// cuts are the places of the numbers, in runes of the text without them.
	// removed[i] is how many runes the numbers before cut i take in s.
	cuts, removed := make([]int, len(numbers)), make([]int, len(numbers)+1)
	at, runes := 0, 0
	for i, number := range numbers {
		plain.WriteString(s[at:number[0]])
		runes += utf8.RuneCountInString(s[at:number[0]])
		cuts[i], removed[i+1] = runes, removed[i]+utf8.RuneCountInString(s[number[0]:number[1]])
		at = number[1]
	}
	plain.WriteString(s[at:])
	text := plain.String()
	hits := append(m.catalogMatches(ctx, text), m.harvestMatches(ctx, text)...)
	if len(hits) == 0 {
		return nil
	}
	source := []rune(text)
	var out []Match
	for _, hit := range hits {
		first, _ := slices.BinarySearch(cuts, hit.Start+1)
		start, next := hit.Start, first
		for ; next < len(cuts) && cuts[next] < hit.End; next++ {
			out = appendLine(out, hit, source, start, cuts[next], removed[next])
			start = cuts[next]
		}
		if next > first {
			out = appendLine(out, hit, source, start, hit.End, removed[next])
		}
	}
	return out
}

// appendLine adds the part of hit on one line, without its line break.
func appendLine(out []Match, hit Match, source []rune, start, end, removed int) []Match {
	line := strings.TrimRight(string(source[start:end]), "\r\n")
	line = strings.TrimSuffix(strings.TrimSuffix(line, `\n`), `\r`)
	if line == "" {
		return out
	}
	hit.Start, hit.End = start+removed, start+removed+utf8.RuneCountInString(line)
	// A reference stands for the whole value, not for one line of it.
	hit.Reference = ""
	return append(out, hit)
}

// numberedRuns returns the byte ranges of numbers that count up line by line.
func numberedRuns(s string) [][2]int {
	found := lineNumber.FindAllStringSubmatchIndex(s, -1)
	var out [][2]int
	previous, inRun := -1, false
	for i, match := range found {
		n, _ := strconv.Atoi(s[match[4]:match[5]]) // At most nine digits.
		if i > 0 && n == previous+1 {
			if !inRun {
				out = append(out, [2]int{found[i-1][2], found[i-1][3]})
			}
			out = append(out, [2]int{match[2], match[3]})
			inRun = true
		} else {
			inRun = false
		}
		previous = n
	}
	return out
}

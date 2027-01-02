package secretcap

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// TextPlace says where a text written to a file begins and ends there.
type TextPlace uint8

const (
	// TextFragment may begin and end inside a line.
	TextFragment TextPlace = iota
	// WholeText begins and ends at a line's edge.
	WholeText
	// TextAfterOpenLine continues the file's last line, which has no line feed.
	TextAfterOpenLine
)

// Misplacement is a reference whose value would break the text around it.
type Misplacement struct {
	// Line is the reference's line in the text, from 1, and Text that line.
	Line int
	Text string
	// Null reports a zero byte in the value, which no text file holds.
	Null bool
	// OpenLine reports that only the unfinished last line of the file is in
	// the way.
	OpenLine bool
}

// Misplaced finds the first reference in an argument's texts whose value cannot
// stand there: one with a zero byte, or one of several lines that shares its
// line with other text.
func (r *Resolution) Misplaced(arguments any, place TextPlace) *Misplacement {
	if r == nil || len(r.values) == 0 {
		return nil
	}
	switch value := arguments.(type) {
	case string:
		return r.misplacedText(value, place)
	case []any:
		for _, item := range value {
			if found := r.Misplaced(item, place); found != nil {
				return found
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(value)) {
			if found := r.Misplaced(value[key], place); found != nil {
				return found
			}
		}
	}
	return nil
}

func (r *Resolution) misplacedText(text string, place TextPlace) *Misplacement {
	for _, span := range secretmatch.ReferenceTokenIndexes(text) {
		start, end := span[0], span[1]
		value := r.values[text[span[2]:span[3]]].value
		null := strings.ContainsRune(value, 0)
		if !null && !strings.ContainsAny(value, "\r\n") {
			continue
		}
		before, after := text[:start], text[end:]
		begins := strings.HasSuffix(before, "\n") || before == "" && place == WholeText
		ends := strings.HasPrefix(after, "\n") || strings.HasPrefix(after, "\r\n") || after == "" && place != TextFragment
		if begins && ends && !null {
			continue
		}
		lineStart := strings.LastIndexByte(before, '\n') + 1
		lineEnd := len(text)
		if next := strings.IndexByte(after, '\n'); next >= 0 {
			lineEnd = end + next
		}
		return &Misplacement{
			Line: strings.Count(before, "\n") + 1, Text: strings.TrimSuffix(text[lineStart:lineEnd], "\r"), Null: null,
			OpenLine: !null && ends && before == "" && place == TextAfterOpenLine,
		}
	}
	return nil
}

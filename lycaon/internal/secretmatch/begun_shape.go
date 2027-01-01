package secretmatch

import (
	"context"
	"regexp"
	"regexp/syntax"
	"sync"
	"unicode/utf8"

	"github.com/zricethezav/gitleaks/v8/detect"
)

// begunShape finds text that is the start of something a rule would match.
type begunShape struct {
	whole *regexp.Regexp
	// begun matches every beginning of whole's language, at the end of a text.
	begun *regexp.Regexp
	// reach is the most bytes a match can hold, or zero when it has no bound.
	reach int
}

func newBegunShape(whole *regexp.Regexp) (begunShape, error) {
	parsed, err := syntax.Parse(whole.String(), syntax.Perl)
	if err != nil {
		return begunShape{}, err
	}
	begun, err := regexp.Compile("(?:" + beginningOf(parsed).String() + `)\z`)
	if err != nil {
		return begunShape{}, err
	}
	shape := begunShape{whole: whole, begun: begun}
	if runes, bounded := longestMatch(parsed); bounded {
		shape.reach = runes * utf8.UTFMax
	}
	return shape, nil
}

// beginningOf returns an expression for every beginning of re's matches, the
// empty one and the whole included.
func beginningOf(re *syntax.Regexp) *syntax.Regexp {
	optional := func(sub *syntax.Regexp) *syntax.Regexp {
		return &syntax.Regexp{Op: syntax.OpQuest, Sub: []*syntax.Regexp{sub}}
	}
	concat := func(first, rest *syntax.Regexp) *syntax.Regexp {
		return &syntax.Regexp{Op: syntax.OpConcat, Sub: []*syntax.Regexp{first, rest}}
	}
	switch re.Op {
	case syntax.OpLiteral:
		out := &syntax.Regexp{Op: syntax.OpEmptyMatch}
		for i := len(re.Rune) - 1; i >= 0; i-- {
			out = optional(concat(&syntax.Regexp{Op: syntax.OpLiteral, Flags: re.Flags, Rune: re.Rune[i : i+1]}, out))
		}
		return out
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return optional(re)
	case syntax.OpCapture, syntax.OpQuest:
		return beginningOf(re.Sub[0])
	case syntax.OpStar, syntax.OpPlus:
		return concat(&syntax.Regexp{Op: syntax.OpStar, Sub: re.Sub}, beginningOf(re.Sub[0]))
	case syntax.OpRepeat:
		if re.Max == 0 {
			return &syntax.Regexp{Op: syntax.OpEmptyMatch}
		}
		return concat(&syntax.Regexp{Op: syntax.OpRepeat, Max: max(-1, re.Max-1), Sub: re.Sub}, beginningOf(re.Sub[0]))
	case syntax.OpConcat:
		out := beginningOf(re.Sub[len(re.Sub)-1])
		for i := len(re.Sub) - 2; i >= 0; i-- {
			out = &syntax.Regexp{Op: syntax.OpAlternate, Sub: []*syntax.Regexp{concat(re.Sub[i], out), beginningOf(re.Sub[i])}}
		}
		return out
	case syntax.OpAlternate:
		out := &syntax.Regexp{Op: syntax.OpAlternate}
		for _, sub := range re.Sub {
			out.Sub = append(out.Sub, beginningOf(sub))
		}
		return out
	case syntax.OpNoMatch, syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText,
		syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
	}
	return &syntax.Regexp{Op: syntax.OpEmptyMatch}
}

// longestMatch returns the most runes re can match, if there is a bound.
func longestMatch(re *syntax.Regexp) (runes int, bounded bool) {
	total, widest := 0, 0
	for _, sub := range re.Sub {
		n, ok := longestMatch(sub)
		if !ok {
			return 0, false
		}
		total, widest = total+n, max(widest, n)
	}
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune), true
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return 1, true
	case syntax.OpStar, syntax.OpPlus:
		return 0, widest == 0
	case syntax.OpRepeat:
		return widest * max(0, re.Max), re.Max >= 0 || widest == 0
	case syntax.OpAlternate:
		return widest, true
	default:
		return total, true
	}
}

// start returns where the earliest unfinished match at the end of text begins,
// or len(text). A match that finished before the end is passed over.
func (b begunShape) start(text string) int {
	from := 0
	if b.reach > 0 && b.reach < len(text) {
		from = originalRuneBoundary(text, len(text)-b.reach)
	}
	for {
		open := b.begun.FindStringIndex(text[from:])
		if open == nil || from+open[0] >= len(text) {
			return len(text)
		}
		done := b.whole.FindStringIndex(text[from:])
		if done == nil || done[0] > open[0] || done[1] == 0 || from+done[1] >= len(text) {
			return from + open[0]
		}
		from += done[1]
	}
}

// begunCatalog compiles the detector's rules once, when an output was first cut.
type begunCatalog struct {
	once   sync.Once
	shapes []begunShape
	err    error
}

func (c *begunCatalog) load(detector *detect.Detector) ([]begunShape, error) {
	c.once.Do(func() {
		expressions := []*regexp.Regexp{urlText}
		if detector != nil {
			for _, rule := range detector.Config.Rules {
				if rule.Regex != nil {
					expressions = append(expressions, rule.Regex)
				}
			}
		}
		for _, expression := range expressions {
			shape, err := newBegunShape(expression)
			if err != nil {
				c.shapes, c.err = nil, err
				return
			}
			c.shapes = append(c.shapes, shape)
		}
	})
	return c.shapes, c.err
}

// openEnd returns the start of the earliest protected value that text, cut off
// at its end, may hold only the beginning of; len(text) when there is none.
func (m *Matcher) openEnd(ctx context.Context, text string, needles []streamNeedle, echoes bool) (int, error) {
	tail := max(0, len(text)-m.screenOverlap())
	tail = originalRuneBoundary(text, tail)
	end := len(text) - begunNeedle(text, needles)
	if echoes {
		end = min(end, begunEcho(text, needles))
	}
	catalog := m.begun
	if catalog == nil {
		catalog = &begunCatalog{}
	}
	shapes, err := catalog.load(m.detector)
	if err != nil {
		return 0, err
	}
	for _, shape := range shapes {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end = min(end, tail+shape.start(text[tail:]))
	}
	return end, nil
}

// ScreenableEnd returns where text, which was cut off at its end, has to stop: at
// end, or before a protected value that end would split or the cut left unfinished.
func (m *Matcher) ScreenableEnd(ctx context.Context, text string, end int) (int, error) {
	memory := &streamMemory{maximum: StreamMemoryBytes, ctx: ctx}
	needles, err := m.streamEvidence(ctx, memory)
	if err != nil {
		return 0, err
	}
	open, err := m.openEnd(ctx, maskReferenceTokens(text).text, needles, false)
	if err != nil {
		return 0, err
	}
	end = min(end, open)
	// A finished value can reach over the start of an unfinished one.
	spans := MatchByteSpans(text, m.screenRaw(ctx, text))
	for changed := true; changed; {
		changed = false
		for _, span := range spans {
			if span.Start < end && span.End > end {
				end, changed = span.Start, true
			}
		}
	}
	return end, nil
}

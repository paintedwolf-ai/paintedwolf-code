package gotreesitter

import (
	"bytes"
	"testing"
)

// A canceled parse ends what reads on inside one step.
func TestCanceledParseEndsTheText(t *testing.T) {
	source := append(bytes.Repeat([]byte("\n"), 1<<20), '@')
	canceled := uint32(1)
	parser := NewParser(&Language{Name: "blank", LexStates: blankDFA()})
	parser.SetCancellationFlag(&canceled)
	defer parser.enterParseBudget()()

	scanner := newExternalLexer(source, 0, 0, 0)
	scanner.work = &parser.work
	for scanner.Lookahead() != 0 {
		scanner.Advance(true)
	}
	if scanner.pos > 2*parseWorkPollInterval {
		t.Errorf("the scanner read %d bytes after the parse was canceled", scanner.pos)
	}

	lexer := NewLexer(blankDFA(), source)
	lexer.work = &parser.work
	if tok := lexer.Next(0); tok.Symbol != 0 || parser.WorkSteps() > 4*uint64(len(source)) {
		t.Errorf("token %+v after %d steps of a canceled parse", tok, parser.WorkSteps())
	}
}

// Going to the end of a run equals reading up to it, whatever the scans before
// remembered.
func TestSkippedRunsEqualReadOnes(t *testing.T) {
	blank := func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' }
	eachBlankText(func(source []byte, ranges []Range) {
		if ranges != nil {
			return
		}
		var blanks blankRun
		var next nextStop
		for _, pos := range []int{0, 1, len(source) / 2, len(source) - 1, 2, 0} {
			lexer := func() *ExternalLexer {
				at := pointAt(source, pos)
				l := newExternalLexer(source, pos, at.Row, at.Column)
				l.blanks, l.next = &blanks, &next
				return l
			}
			read, line := lexer(), lexer()
			for blank(read.Lookahead()) {
				end := read.Lookahead() == '\n'
				read.Advance(true)
				if end {
					*line = *read
				}
			}
			lines := int(line.point.Row - pointAt(source, pos).Row)
			until := lexer()
			for until.Lookahead() != 0 && until.Lookahead() != '@' {
				until.Advance(true)
			}
			for name, c := range map[string]struct {
				want *ExternalLexer
				move func(*ExternalLexer) bool
			}{
				"last line": {line, func(l *ExternalLexer) bool { return l.SkipBlankLines(true) == lines }},
				"blanks":    {read, func(l *ExternalLexer) bool { return l.SkipBlanks(true) == lines }},
				"character": {until, func(l *ExternalLexer) bool { return l.AdvanceUntilAny("@", true) == (until.pos > pos) }},
			} {
				got := lexer()
				if !c.move(got) || got.pos != c.want.pos || got.point != c.want.point || got.startPos != c.want.startPos || got.startPoint != c.want.startPoint {
					t.Fatalf("%s of %q from %d: %d %v, want %d %v", name, source, pos, got.pos, got.point, c.want.pos, c.want.point)
				}
			}
		}
	})
}

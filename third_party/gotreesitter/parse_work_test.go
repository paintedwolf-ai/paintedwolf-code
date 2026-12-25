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

// Going to the last blank line equals reading up to it, whatever the scans
// before remembered.
func TestSkippedBlankLinesEqualReadOnes(t *testing.T) {
	eachBlankText(func(source []byte, ranges []Range) {
		if ranges != nil {
			return
		}
		var run blankRun
		for _, pos := range []int{0, 1, 2, 3, 4, 5, 2, 0} {
			column := uint32(pos - bytes.LastIndexByte(source[:pos], '\n') - 1)
			row := uint32(bytes.Count(source[:pos], []byte("\n")))
			skipped := newExternalLexer(source, pos, row, column)
			skipped.blanks = &run
			lines := skipped.SkipBlankLines(true)

			read := newExternalLexer(source, pos, row, column)
			last := *read
			for want := 0; ; {
				r := read.Lookahead()
				if r != ' ' && r != '\t' && r != '\n' {
					if skipped.pos != last.pos || skipped.point != last.point || skipped.startPos != last.startPos || lines != want {
						t.Fatalf("%q from %d: at %d %v after %d lines, want %d %v after %d", source, pos, skipped.pos, skipped.point, lines, last.pos, last.point, want)
					}
					break
				}
				read.Advance(true)
				if r == '\n' {
					last = *read
					want++
				}
			}
		}
	})
}

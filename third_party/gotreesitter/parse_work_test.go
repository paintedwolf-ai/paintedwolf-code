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

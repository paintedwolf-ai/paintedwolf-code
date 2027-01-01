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

// stoppedTokenSource reaches a limit while it reads, and then ends the text.
type stoppedTokenSource struct {
	parser *Parser
	tokens []Token
	end    uint32
}

func (s *stoppedTokenSource) Next() Token {
	if len(s.tokens) == 0 {
		s.parser.markActiveParseStopped(ParseStopTimeout)
		return Token{StartByte: s.end, EndByte: s.end}
	}
	tok := s.tokens[0]
	s.tokens = s.tokens[1:]
	return tok
}

// A limit that ends the text inside a step stays the reason, whether the parser
// takes the shorter text or not.
func TestAStopInsideAStepStaysTheReason(t *testing.T) {
	number := Token{Symbol: 1, StartByte: 0, EndByte: 1}
	plus := Token{Symbol: 2, StartByte: 1, EndByte: 2}
	for source, tokens := range map[string][]Token{
		"1":  {number},
		"1+": {number, plus},
		"+":  {{Symbol: 2, StartByte: 0, EndByte: 1}},
	} {
		parser := NewParser(buildArithmeticLanguage())
		parser.SetTimeoutMicros(1 << 40)
		tree, err := parser.ParseWithTokenSource([]byte(source), &stoppedTokenSource{parser: parser, tokens: tokens, end: uint32(len(source))})
		if err != nil {
			t.Fatalf("%q: %v", source, err)
		}
		if got := tree.ParseStopReason(); got != ParseStopTimeout {
			t.Errorf("%q: the parse reports %q after a timeout", source, got)
		}
		tree.Release()
	}
}

// A hidden token that is missing beside or instead of the visible one keeps the
// wrapper: only a visible leaf that stands alone takes the alias itself.
func TestOnlyALoneVisibleLeafTakesTheAlias(t *testing.T) {
	meta := []SymbolMetadata{{Name: "EOF"}, {Name: "_hidden"}, {Name: "word", Visible: true}, {Name: "_end"}, {Name: "name", Visible: true, Named: true}}
	leaf := func(symbol Symbol, missing bool) *Node {
		n := &Node{symbol: symbol}
		n.setMissing(missing)
		return n
	}
	for name, c := range map[string]struct {
		children []*Node
		takes    bool
	}{
		"visible leaf":                       {[]*Node{leaf(2, false)}, true},
		"visible leaf, hidden token":         {[]*Node{leaf(2, false), leaf(3, false)}, true},
		"visible leaf, hidden missing token": {[]*Node{leaf(2, false), leaf(3, true)}, false},
		"hidden missing token":               {[]*Node{leaf(3, true)}, false},
		"hidden token":                       {[]*Node{leaf(3, false)}, false},
		"two visible leaves":                 {[]*Node{leaf(2, false), leaf(2, false)}, false},
	} {
		wrapper := &Node{symbol: 1, children: []*Node{{symbol: 1, children: c.children}}}
		if got := flattenedVisibleAliasTarget(wrapper, meta, 4, len(meta)); (got != nil) != c.takes || got != nil && got != c.children[0] {
			t.Errorf("%s: %v takes the alias", name, got)
		}
	}
}

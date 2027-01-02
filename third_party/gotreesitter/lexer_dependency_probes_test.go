package gotreesitter

import "testing"

func TestPreferredTokenRetainsDiscardedProbeFrontier(t *testing.T) {
	lang := &Language{
		SymbolNames: []string{"end", "a", "b"},
		LexModes:    []LexMode{{LexState: 0, AfterWhitespaceLexState: 2}},
		LexStates: []LexState{
			{Default: -1, EOF: -1, Transitions: []LexTransition{
				{Lo: ' ', Hi: ' ', NextState: 0, Skip: true},
				{Lo: 'a', Hi: 'a', NextState: 1},
			}},
			{Default: -1, EOF: -1, AcceptToken: 1},
			{Default: -1, EOF: -1, Transitions: []LexTransition{
				{Lo: ' ', Hi: ' ', NextState: 2, Skip: true},
				{Lo: 'a', Hi: 'a', NextState: 2, Skip: true},
				{Lo: 'b', Hi: 'b', NextState: 3},
			}},
			{Default: -1, EOF: -1, AcceptToken: 2, Transitions: []LexTransition{{Lo: 'b', Hi: 'b', NextState: 3}}},
		},
	}
	d := &dfaTokenSource{language: lang, lexer: NewLexer(lang.LexStates, []byte(" a bbbb!"))}
	token, _, _, _ := d.scanPreferredTokenForState(0)
	if token.Symbol != 1 || token.StartByte != 1 || token.EndByte != 2 {
		t.Fatalf("selected token changed: %+v", token)
	}
	if token.lexerLookaheadEndByte != 8 {
		t.Fatalf("frontier=%d, want discarded probe frontier 8", token.lexerLookaheadEndByte)
	}
}

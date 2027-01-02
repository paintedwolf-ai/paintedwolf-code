package gotreesitter

import "testing"

// A state that only reduces needs no lookahead, whatever scanner tokens and
// trivia it also reduces or skips on. One that shifts a token does, and a scanner
// token counts as much as any other: a file goes on after it.
func TestRepairNoLookaheadLexModesKeepsStatesThatShift(t *testing.T) {
	lang := &Language{
		TokenCount:      5,
		StateCount:      4,
		ExternalSymbols: []Symbol{2},
		LexModes: []LexMode{
			{},
			{LexState: 7},
			{LexState: 9},
			{LexState: 11},
		},
		ParseActions: []ParseActionEntry{
			{},
			{Actions: []ParseAction{{Type: ParseActionReduce}}},
			{Actions: []ParseAction{{Type: ParseActionShift}}},
			{Actions: []ParseAction{{Type: ParseActionShift, Extra: true}}},
			{Actions: []ParseAction{{Type: ParseActionShift}}},
		},
		ParseTable: [][]uint16{
			make([]uint16, 5),
			{1, 0, 1, 3, 0},
			{1, 0, 1, 0, 4},
			{1, 0, 2, 3, 0},
		},
	}

	RepairNoLookaheadLexModes(lang)

	if got := lang.LexModes[1].LexStateIndex(); got != noLookaheadLexState {
		t.Fatalf("LexModes[1].LexState = %d, want %d", got, noLookaheadLexState)
	}
	if got := lang.LexModes[2].LexStateIndex(); got != 9 {
		t.Fatalf("LexModes[2].LexState = %d, want 9", got)
	}
	if got := lang.LexModes[3].LexStateIndex(); got != 11 {
		t.Fatalf("LexModes[3].LexState = %d, want 11", got)
	}
}

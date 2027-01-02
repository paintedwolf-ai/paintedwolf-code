//go:build !grammar_subset || grammar_subset_hcl

// Code generated from tree-sitter parser.c; DO NOT EDIT.
// Source: https://github.com/tree-sitter-grammars/tree-sitter-hcl 64ad62785d442eb4d45df3a1764962dafd5bc98b src/parser.c

package grammars

// hclExternalLexStates mirrors C tree-sitter ts_external_scanner_states.
var hclExternalLexStates = [][]bool{
	/*  0 */ {false, false, false, false, false, false, false, false},
	/*  1 */ {true, true, true, true, true, true, true, true},
	/*  2 */ {true, false, false, false, false, false, false, false},
	/*  3 */ {true, false, false, false, true, false, false, false},
	/*  4 */ {false, false, false, false, true, false, false, false},
	/*  5 */ {false, false, false, false, false, false, true, false},
	/*  6 */ {false, false, true, true, false, true, false, false},
	/*  7 */ {false, true, true, true, false, true, false, false},
	/*  8 */ {false, false, true, true, false, true, false, true},
	/*  9 */ {false, true, true, false, false, false, false, false},
	/* 10 */ {false, false, false, false, false, false, false, true},
	/* 11 */ {false, true, false, false, false, false, false, false},
}

func init() {
	RegisterExternalLexStates("hcl", hclExternalLexStates)
}

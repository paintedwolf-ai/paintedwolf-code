//go:build !grammar_subset || grammar_subset_xml

// Code generated from tree-sitter parser.c; DO NOT EDIT.
// Source: https://github.com/tree-sitter-grammars/tree-sitter-xml 5000ae8f22d11fbe93939b05c1e37cf21117162d xml/src/parser.c

package grammars

// xmlExternalLexStates mirrors C tree-sitter ts_external_scanner_states.
var xmlExternalLexStates = [][]bool{
	/*  0 */ {false, false, false, false, false, false, false, false, false, false, false},
	/*  1 */ {true, true, true, true, true, true, true, true, true, true, true},
	/*  2 */ {false, false, true, false, false, false, false, false, false, false, false},
	/*  3 */ {false, false, true, true, false, false, false, false, false, false, false},
	/*  4 */ {true, false, false, false, false, true, true, false, false, false, false},
	/*  5 */ {false, false, false, false, false, false, false, false, false, false, true},
	/*  6 */ {false, false, false, false, true, false, false, false, false, false, false},
	/*  7 */ {false, false, false, false, false, false, false, true, false, false, false},
	/*  8 */ {true, false, false, false, false, false, false, false, false, false, false},
	/*  9 */ {false, false, false, false, false, false, false, false, true, false, false},
	/* 10 */ {false, true, false, false, false, false, false, false, false, false, false},
}

func init() {
	RegisterExternalLexStates("xml", xmlExternalLexStates)
}

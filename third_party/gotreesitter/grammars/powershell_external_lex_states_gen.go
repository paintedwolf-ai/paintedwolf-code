//go:build !grammar_subset || grammar_subset_powershell

// Code generated from tree-sitter parser.c; DO NOT EDIT.
// Source: https://github.com/airbus-cert/tree-sitter-powershell 65ea6919e816a7ac142acec7ee72757f89db8439 src/parser.c

package grammars

// powershellExternalLexStates mirrors C tree-sitter ts_external_scanner_states.
var powershellExternalLexStates = [][]bool{
	/* 0 */ {false, false},
	/* 1 */ {true, true},
	/* 2 */ {true, false},
	/* 3 */ {false, true},
}

func init() {
	RegisterExternalLexStates("powershell", powershellExternalLexStates)
}

package syntaxhealth

import (
	"context"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// Grammar recovery can hide invalid Python string and statement structure.
func pythonStructuralFaults(ctx context.Context, root *gotreesitter.Node, language *gotreesitter.Language, src []byte) []fault {
	var out []fault
	eachNode(ctx, root, func(node *gotreesitter.Node) {
		typ := node.Type(language)
		if typ == "string" {
			out = append(out, pythonStringLineFaults(node, language, src)...)
		}
		if typ == "string_start" && node.Parent() != nil && node.Parent().Type(language) != "string" {
			out = append(out, faultAt(node, DiagnosticMissing))
			return
		}
		if node.ChildCount() != 0 || typ != "try" || string(node.Text(src)) != "try" {
			return
		}
		statement := node.Parent()
		for statement != nil && statement.Type(language) != "try_statement" {
			statement = statement.Parent()
		}
		if statement == nil || !pythonTryHasHandler(statement, language) {
			out = append(out, faultAt(node, DiagnosticError))
		}
	})
	return out
}

func pythonTryHasHandler(statement *gotreesitter.Node, language *gotreesitter.Language) bool {
	for _, child := range statement.Children() {
		if child == nil {
			continue
		}
		switch child.Type(language) {
		case "except_clause", "finally_clause":
			return true
		}
	}
	return false
}

func pythonStringLineFaults(node *gotreesitter.Node, language *gotreesitter.Language, src []byte) []fault {
	if node.ChildCount() == 0 {
		return nil
	}
	opening := string(node.Child(0).Text(src))
	if strings.HasSuffix(opening, "\"\"\"") || strings.HasSuffix(opening, "'''") {
		return nil
	}
	start := int(node.Child(0).EndByte())
	for i := 1; i < node.ChildCount(); i++ {
		child := node.Child(i)
		// Replacement expressions may span lines. Literal gaps may be absent
		// from the tree, so validate source spans between those expressions.
		if child.Type(language) != "interpolation" {
			continue
		}
		if pythonUnescapedLineBreak(string(src[start:child.StartByte()])) {
			return []fault{faultAt(node, DiagnosticError)}
		}
		start = int(child.EndByte())
	}
	if pythonUnescapedLineBreak(string(src[start:node.EndByte()])) {
		return []fault{faultAt(node, DiagnosticError)}
	}
	return nil
}

func pythonUnescapedLineBreak(text string) bool {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
			if i+1 < len(text) && text[i] == '\r' && text[i+1] == '\n' {
				i++
			}
		case '\n', '\r':
			return true
		}
	}
	return false
}

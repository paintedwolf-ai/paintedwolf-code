package syntaxhealth

import (
	"strings"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
)

// cssLeadingMarkupReport flags leading HTML/XML wrapper tags (<style>, <css>)
// while allowing the legacy top-level <!-- comment token.
func cssLeadingMarkupReport(src []byte) (Report, bool) {
	text := strings.TrimLeft(string(src), " \t\r\n\f\ufeff")
	if !strings.HasPrefix(text, "<") || strings.HasPrefix(text, "<!--") {
		return Report{}, false
	}
	start := len(src) - len(text)
	prefix := string(src[:start])
	row := strings.Count(prefix, "\n") + 1
	last := strings.LastIndex(prefix, "\n")
	col := utf8.RuneCountInString(prefix[last+1:]) + 1
	return Report{
		Language: "css",
		Status:   StatusBroken,
		Burden:   Burden{SpanBytes: 1, Faults: 1},
		Diagnostics: []Diagnostic{{
			Row: row, Col: col, EndRow: row, EndCol: col + 1,
			StartByte: start, EndByte: start + 1, Snippet: "<",
			Kind: DiagnosticError, NodeType: "invalid_stylesheet_token",
		}},
	}, true
}

// cssStructuralFaults detects broken CSS constructs that tree-sitter-css
// accepts without emitting an ERROR or MISSING node.
func cssStructuralFaults(root *gotreesitter.Node, language *gotreesitter.Language, src []byte) []fault {
	var out []fault
	gotreesitter.Walk(root, func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		if node == nil || len(out) >= maxCollectedFaults {
			return gotreesitter.WalkContinue
		}
		switch node.Type(language) {
		case "declaration":
			if node.Parent() != nil && node.Parent().Type(language) == "stylesheet" {
				out = append(out, fault{
					node: node, start: int(node.StartByte()), end: int(node.EndByte()), kind: DiagnosticError,
				})
				return gotreesitter.WalkContinue
			}
			if faultItem, ok := cssDeclarationValueFault(node, language, src); ok {
				out = append(out, faultItem)
			}
		case "string_value":
			if pythonUnescapedLineBreak(cssStringInterior(string(node.Text(src)))) {
				out = append(out, fault{
					node: node, start: int(node.StartByte()), end: int(node.EndByte()), kind: DiagnosticError,
				})
			}
		}
		return gotreesitter.WalkContinue
	})
	return out
}

func cssDeclarationValueFault(node *gotreesitter.Node, language *gotreesitter.Language, src []byte) (fault, bool) {
	var propName string
	valueCount := 0
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		if child == nil {
			continue
		}
		typ := child.Type(language)
		if typ == "property_name" {
			propName = strings.TrimSpace(string(child.Text(src)))
			continue
		}
		if typ == "important" {
			continue
		}
		if child.EndByte() <= child.StartByte() || strings.TrimSpace(string(child.Text(src))) == "" {
			if strings.HasPrefix(propName, "--") {
				return fault{}, false
			}
			return fault{
				node: node, start: int(node.StartByte()), end: int(node.EndByte()), kind: DiagnosticError,
			}, true
		}
		if typ == "plain_value" && strings.Contains(string(child.Text(src)), ":") {
			return fault{
				node: child, start: int(child.StartByte()), end: int(child.EndByte()), kind: DiagnosticError,
			}, true
		}
		valueCount++
	}
	if valueCount == 0 && !strings.HasPrefix(propName, "--") {
		return fault{
			node: node, start: int(node.StartByte()), end: int(node.EndByte()), kind: DiagnosticError,
		}, true
	}
	return fault{}, false
}

func cssStringInterior(raw string) string {
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		return raw[1 : len(raw)-1]
	}
	if len(raw) >= 1 && (raw[0] == '"' || raw[0] == '\'') {
		return raw[1:]
	}
	return raw
}

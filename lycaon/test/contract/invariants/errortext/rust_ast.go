package errortext

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
)

var rustNormalizingMethods = map[string]bool{
	"to_ascii_lowercase": true,
	"to_lowercase":       true,
	"to_uppercase":       true,
	"trim":               true,
	"trim_start":         true,
	"trim_end":           true,
	"trim_start_matches": true,
	"trim_end_matches":   true,
	"as_str":             true,
	"as_ref":             true,
}

func collectRustParamErrors(fnNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte) map[string]bool {
	out := map[string]bool{}
	returnsError := false
	if ret := fnNode.ChildByFieldName("return_type", lang); ret != nil {
		returnsError = typeLooksLikeError(ret.Text(src))
	}
	params := fnNode.ChildByFieldName("parameters", lang)
	if params == nil {
		return out
	}
	for i := 0; i < params.NamedChildCount(); i++ {
		p := params.NamedChild(i)
		if p == nil || p.Type(lang) != "parameter" {
			continue
		}
		typeNode := p.ChildByFieldName("type", lang)
		patNode := p.ChildByFieldName("pattern", lang)
		if typeNode == nil || patNode == nil {
			continue
		}
		typeText := typeNode.Text(src)
		if typeLooksLikeError(typeText) || (returnsError && strings.Contains(typeText, "Display")) {
			addPatternIdents(patNode, lang, src, out)
		}
	}
	return out
}

func typeLooksLikeError(typeText string) bool {
	if strings.Contains(typeText, "Result<") {
		return false
	}
	for _, tok := range strings.FieldsFunc(typeText, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_')
	}) {
		if tok == "Error" || strings.HasSuffix(tok, "Error") || strings.HasSuffix(tok, "Err") {
			return true
		}
	}
	return false
}

func collectScopeErrPatterns(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, errVars map[string]bool) {
	var walk func(node *gotreesitter.Node)
	walk = func(node *gotreesitter.Node) {
		if node == nil {
			return
		}
		typ := node.Type(lang)
		if node != root && (typ == "closure_expression" || typ == "function_item") {
			return
		}
		if typ == "tuple_struct_pattern" {
			typeNode := node.ChildByFieldName("type", lang)
			if typeNode != nil {
				t := typeNode.Text(src)
				if t == "Err" || strings.HasSuffix(t, "::Err") {
					for i := 0; i < node.NamedChildCount(); i++ {
						c := node.NamedChild(i)
						if c != nil && c != typeNode {
							addPatternIdents(c, lang, src, errVars)
						}
					}
				}
			}
		}
		for i := 0; i < node.NamedChildCount(); i++ {
			walk(node.NamedChild(i))
		}
	}
	walk(root)
}

func propagateRustTextVars(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, errVars, textVars map[string]bool) {
	changed := true
	for changed {
		changed = false
		var walk func(node *gotreesitter.Node)
		walk = func(node *gotreesitter.Node) {
			if node == nil {
				return
			}
			typ := node.Type(lang)
			if node != root && (typ == "closure_expression" || typ == "function_item") {
				return
			}
			switch typ {
			case "let_declaration":
				pat := node.ChildByFieldName("pattern", lang)
				val := node.ChildByFieldName("value", lang)
				if pat != nil && val != nil {
					if isRustErrorExpr(val, lang, src, errVars) {
						if addPatternIdents(pat, lang, src, errVars) {
							changed = true
						}
					} else if isRustErrorTextExpr(val, lang, src, errVars, textVars) {
						if addPatternIdents(pat, lang, src, textVars) {
							changed = true
						}
					}
				}
			case "assignment_expression":
				left := node.ChildByFieldName("left", lang)
				right := node.ChildByFieldName("right", lang)
				if left != nil && right != nil && left.Type(lang) == "identifier" {
					name := left.Text(src)
					if isRustErrorTextExpr(right, lang, src, errVars, textVars) && !textVars[name] {
						textVars[name] = true
						changed = true
					}
				}
			}
			for i := 0; i < node.NamedChildCount(); i++ {
				walk(node.NamedChild(i))
			}
		}
		walk(root)
	}
}

func isRustErrorExpr(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, errVars map[string]bool) bool {
	node = unwrapRustExpr(node, lang)
	if node == nil {
		return false
	}
	switch node.Type(lang) {
	case "identifier":
		return errVars[node.Text(src)]
	case "call_expression":
		fnExpr := node.ChildByFieldName("function", lang)
		if fnExpr != nil && fnExpr.Type(lang) == "field_expression" {
			field := fnExpr.ChildByFieldName("field", lang)
			recv := fnExpr.ChildByFieldName("value", lang)
			if field == nil || recv == nil {
				return false
			}
			name := field.Text(src)
			if name == "unwrap_err" {
				return true
			}
			if name == "source" && isRustErrorExpr(recv, lang, src, errVars) {
				return true
			}
		}
	}
	return false
}

func isRustErrorTextExpr(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, errVars, textVars map[string]bool) bool {
	node = unwrapRustExpr(node, lang)
	if node == nil {
		return false
	}
	switch node.Type(lang) {
	case "identifier":
		return textVars[node.Text(src)]
	case "call_expression":
		fnExpr := node.ChildByFieldName("function", lang)
		if fnExpr == nil || fnExpr.Type(lang) != "field_expression" {
			return false
		}
		field := fnExpr.ChildByFieldName("field", lang)
		recv := fnExpr.ChildByFieldName("value", lang)
		if field == nil || recv == nil {
			return false
		}
		method := field.Text(src)
		if method == "to_string" && isRustErrorExpr(recv, lang, src, errVars) {
			return true
		}
		if rustNormalizingMethods[method] {
			return isRustErrorTextExpr(recv, lang, src, errVars, textVars)
		}
	case "macro_invocation":
		mac := node.ChildByFieldName("macro", lang)
		if mac == nil || mac.Text(src) != "format" {
			return false
		}
		return formatMacroUsesError(node, lang, src, errVars)
	}
	return false
}

func formatMacroUsesError(macroNode *gotreesitter.Node, lang *gotreesitter.Language, src []byte, errVars map[string]bool) bool {
	if len(errVars) == 0 {
		return false
	}
	var found bool
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil || found {
			return
		}
		switch n.Type(lang) {
		case "identifier":
			if errVars[n.Text(src)] {
				found = true
				return
			}
		case "string_literal":
			text := n.Text(src)
			for v := range errVars {
				if strings.Contains(text, "{"+v+"}") || strings.Contains(text, "{"+v+":") {
					found = true
					return
				}
			}
		}
		for i := 0; i < n.NamedChildCount(); i++ {
			walk(n.NamedChild(i))
		}
	}
	for i := 0; i < macroNode.NamedChildCount(); i++ {
		c := macroNode.NamedChild(i)
		if c != nil && c.Type(lang) == "token_tree" {
			walk(c)
		}
	}
	return found
}

func unwrapRustExpr(node *gotreesitter.Node, lang *gotreesitter.Language) *gotreesitter.Node {
	for node != nil {
		switch node.Type(lang) {
		case "parenthesized_expression":
			if node.NamedChildCount() == 1 {
				node = node.NamedChild(0)
				continue
			}
		case "reference_expression":
			if val := node.ChildByFieldName("value", lang); val != nil {
				node = val
				continue
			}
		}
		return node
	}
	return nil
}

func addPatternIdents(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, out map[string]bool) bool {
	if node == nil {
		return false
	}
	added := false
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if n.Type(lang) == "identifier" {
			name := n.Text(src)
			if name != "_" && !out[name] {
				out[name] = true
				added = true
			}
			return
		}
		for i := 0; i < n.NamedChildCount(); i++ {
			walk(n.NamedChild(i))
		}
	}
	walk(node)
	return added
}

func binaryOperator(node *gotreesitter.Node, src []byte) string {
	for i := 0; i < node.ChildCount(); i++ {
		c := node.Child(i)
		if c != nil && !c.IsNamed() {
			t := c.Text(src)
			if t == "==" || t == "!=" {
				return t
			}
		}
	}
	return ""
}

func isEmptyRustString(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	node = unwrapRustExpr(node, lang)
	return node != nil && node.Type(lang) == "string_literal" && strings.TrimSpace(strings.Trim(node.Text(src), `"`)) == ""
}

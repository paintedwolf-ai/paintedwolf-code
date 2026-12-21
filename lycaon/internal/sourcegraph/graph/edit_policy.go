package graph

import (
	"go/token"
	"strings"
	"unicode"
	"unicode/utf8"
)

type namePolicy uint8

const (
	nameUnsupported namePolicy = iota
	nameSyntaxOnly
	nameCaseInsensitive
	nameGo
	namePython
	nameLeadingUnderscore
	nameJava
	nameC
	nameFirstCase
	nameOCaml
	nameElixir
	nameXML
)

type editKind int

const (
	unavailable editKind = iota
	inapplicable
	callable
	label
)

func (d descriptor) edit(op string) (editKind, string, string) {
	switch {
	case d.scope == structural && op == "retarget":
		return inapplicable, "inapplicable", "no callable sites"
	case d.construct == "range_selector":
		return inapplicable, "inapplicable", "selector and built-in ownership is external"
	case d.construct == "json_pointer" && op == "references":
		return inapplicable, "inapplicable", "document keys have no external reference model"
	case d.labelEdits():
		return label, "partial", "unique document identifier and fully resolved references"
	case d.direct():
		return callable, "partial", "closed direct functions, matching declaration signatures, no dynamic forms"
	case d.scope == lexical:
		return callable, "partial", "direct identifiers in a complete lexical scope, with a binding recheck"
	}
	return unavailable, "unsupported", "no reversible provider for this construct"
}

func (d *document) preserveName(original, next string) bool {
	if !identifier(next) || original == next {
		return false
	}
	origFirst, _ := utf8.DecodeRuneInString(original)
	nextFirst, _ := utf8.DecodeRuneInString(next)
	switch d.provider.names {
	case nameUnsupported:
		return false
	case nameSyntaxOnly:
		return true
	case nameCaseInsensitive:
		return !strings.EqualFold(original, next)
	case nameGo:
		return !token.IsKeyword(next) && next != "_" && next != "init" && token.IsExported(original) == token.IsExported(next)
	case namePython:
		return strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_") && !isPythonReserved(next)
	case nameLeadingUnderscore:
		return strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_")
	case nameJava:
		return !isJavaReserved(next)
	case nameC:
		return unicode.IsLetter(nextFirst)
	case nameFirstCase:
		return unicode.IsUpper(origFirst) == unicode.IsUpper(nextFirst)
	case nameOCaml:
		return !unicode.IsUpper(nextFirst)
	case nameElixir:
		return strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_") && unicode.IsUpper(origFirst) == unicode.IsUpper(nextFirst)
	case nameXML:
		return !strings.HasPrefix(strings.ToLower(next), "xml")
	default:
		return false
	}
}

// isPythonReserved reports Python's hard reserved keywords (keyword.kwlist)
// that the ABI-14 Tree-sitter Python grammar accepts in identifier slots.
// Contextual soft keywords (such as match, case, type) are not hard keywords
// and remain governed by reparse at the edited syntax position.
func isPythonReserved(name string) bool {
	switch name {
	case "False", "None", "True", "and", "as", "assert", "async", "await",
		"break", "class", "continue", "def", "del", "elif", "else", "except",
		"finally", "for", "from", "global", "if", "import", "in", "is",
		"lambda", "nonlocal", "not", "or", "pass", "raise", "return", "try",
		"while", "with", "yield":
		return true
	}
	return false
}

// isJavaReserved reports Java's hard reserved keywords, boolean/null literals,
// and standalone underscore (JLS §3.9) that the ABI-14 Tree-sitter Java grammar
// accepts in identifier slots. Contextual keywords (such as record, var, yield)
// remain governed by reparse at the edited syntax position.
func isJavaReserved(name string) bool {
	switch name {
	case "_", "abstract", "assert", "boolean", "break", "byte", "case", "catch",
		"char", "class", "const", "continue", "default", "do", "double", "else",
		"enum", "extends", "false", "final", "finally", "float", "for", "goto",
		"if", "implements", "import", "instanceof", "int", "interface", "long",
		"native", "new", "null", "package", "private", "protected", "public",
		"return", "short", "static", "strictfp", "super", "switch",
		"synchronized", "this", "throw", "throws", "transient", "true", "try",
		"void", "volatile", "while":
		return true
	}
	return false
}

func (u *unit) hasGeneratorDirective() bool {
	if u.malformed {
		return false
	}
	for _, c := range u.comments {
		if !u.beforeFirstNode(c) {
			break
		}
		if c.Column != 1 {
			continue
		}
		raw := u.text[c.Start:c.End]
		switch u.file.Lang {
		case "go":
			if isGoGeneratedDirective(raw) {
				return true
			}
		case "python":
			if isPythonGeneratedDirective(raw) {
				return true
			}
		}
	}
	return false
}

func (u *unit) beforeFirstNode(c CommentSpan) bool {
	if first := u.first[0]; first > 0 {
		return c.End <= u.nodes[first].Start
	}
	return true
}

func isGoGeneratedDirective(raw string) bool {
	raw = strings.TrimSuffix(raw, "\r")
	rest, ok := strings.CutPrefix(raw, "// Code generated ")
	if !ok {
		return false
	}
	return rest == "DO NOT EDIT." || strings.HasSuffix(rest, " DO NOT EDIT.")
}

func isPythonGeneratedDirective(raw string) bool {
	raw = strings.TrimSuffix(raw, "\r")
	body, ok := strings.CutPrefix(raw, "#")
	if !ok {
		return false
	}
	body = strings.TrimSpace(body)
	return body == "@generated" || strings.HasPrefix(body, "@generated ") || strings.HasPrefix(body, "@generated:")
}
func (u *unit) declarationName(i int) int {
	switch u.file.Lang {
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" && u.first[i] > 0 {
			return u.field(u.first[i], "pattern")
		}

	case "commonlisp", "scheme":
		return u.first[i]
	case "clojure":
		return u.word(u.next[u.first[i]])
	case "julia":
		if u.nodes[i].Kind == "assignment" {
			return u.first[u.first[i]]
		}
	case "elixir":
		if args := u.next[u.first[i]]; args > 0 && u.first[args] > 0 {
			return u.first[u.first[args]]
		}
	}
	name := u.field(i, "name", "declarator", "function", "lhs", "pattern")
	if name < 0 && has("kotlin powershell", u.file.Lang) {
		name = u.first[i]
	}
	if name > 0 && u.nodes[name].Kind == "function_declarator" {
		return u.field(name, "declarator")
	}
	if name < 0 && u.file.Lang == "cairo" {
		return u.firstName(i)
	}
	return u.word(name)
}

func (d descriptor) labelEdits() bool {
	return d.scope == structural && has("anchor stage label_control local_traversal json_pointer namespace imported_message", d.construct)
}

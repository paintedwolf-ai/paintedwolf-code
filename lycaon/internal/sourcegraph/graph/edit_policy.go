package graph

import (
	"go/token"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type namePolicy uint8

const (
	nameUnsupported namePolicy = iota
	nameSyntaxOnly
	nameJS
	nameCaseInsensitive
	nameGo
	nameLeadingUnderscore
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
		return inapplicable, relation.SupportInapplicable, "no callable sites"
	case d.construct == "range_selector":
		return inapplicable, relation.SupportInapplicable, "selector and built-in ownership is external"
	case d.construct == "json_pointer" && op == "references":
		return inapplicable, relation.SupportInapplicable, "document keys have no external reference model"
	case d.labelEdits():
		return label, relation.SupportPartial, "unique document identifier and fully resolved references"
	case d.direct():
		return callable, relation.SupportPartial, "closed direct functions, matching declaration signatures, no dynamic forms"
	case d.scope == lexical:
		return callable, relation.SupportPartial, "direct identifiers in a complete lexical scope, with a binding recheck"
	}
	return unavailable, "unsupported", "no reversible provider for this construct"
}

func (d *document) preserveName(declKind, original, next string) bool {
	if !identifier(next) || original == next {
		return false
	}
	if providerReserved[d.unit.file.Lang][next] {
		return false
	}
	origFirst, _ := utf8.DecodeRuneInString(original)
	nextFirst, _ := utf8.DecodeRuneInString(next)
	switch d.provider.names {
	case nameUnsupported:
		return false
	case nameSyntaxOnly:
		return true
	case nameJS:
		if next == "await" && declKind != "method_definition" && d.unit.isJSModule() {
			return false
		}
		return true
	case nameCaseInsensitive:
		return !strings.EqualFold(original, next)
	case nameGo:
		return !token.IsKeyword(next) && next != "_" && next != "init" && token.IsExported(original) == token.IsExported(next)
	case nameLeadingUnderscore:
		return strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_")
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

func (u *unit) isJSModule() bool {
	lower := strings.ToLower(u.file.Path)
	if strings.HasSuffix(lower, ".mjs") || strings.HasSuffix(lower, ".mts") {
		return true
	}
	for _, n := range u.nodes {
		if n.Kind == "import_statement" || n.Kind == "export_statement" {
			return true
		}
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
	case "cairo":
		if u.nodes[i].Kind == "function_item" {
			for c := u.first[i]; c > 0; c = u.next[c] {
				if u.nodes[c].Kind == "function" {
					return u.word(u.field(c, "name"))
				}
			}
		}
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" && u.first[i] > 0 {
			return u.field(u.first[i], "pattern")
		}

	case "commonlisp":
		if u.nodes[i].Kind == "defun" {
			if hdr := u.first[i]; hdr > 0 {
				return u.field(hdr, "function_name")
			}
		}
		if u.first[i] > 0 && u.nodes[u.first[i]].Kind == "defun" {
			if hdr := u.first[u.first[i]]; hdr > 0 {
				return u.field(hdr, "function_name")
			}
		}
		return u.first[i]
	case "scheme":
		head := u.first[i]
		if head > 0 && u.raw(head) == "define" && u.next[head] > 0 {
			name := u.next[head]
			for name > 0 && u.nodes[name].Kind == "list" && u.first[name] > 0 {
				name = u.first[name]
			}
			return name
		}
		return head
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

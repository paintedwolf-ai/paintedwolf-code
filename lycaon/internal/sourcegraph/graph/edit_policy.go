package graph

import (
	"go/token"
	"strings"
	"unicode"
	"unicode/utf8"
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
	if !identifier(next) || original == next || d.provider.direct() && (has("if then elif else end while for foreach return throw break continue class function fun def object sub try catch finally operator static private public protected switch case package use import from require using namespace module export library void this self super new const let val var true false nil null async await yield int string bool float double char long", strings.ToLower(next)) || strings.HasPrefix(original, "_") != strings.HasPrefix(next, "_")) {
		return false
	}
	switch d.unit.file.Lang {
	case "xml":
		return !strings.HasPrefix(strings.ToLower(next), "xml")
	case "proto":
		return !has("syntax option message package enum service rpc returns import repeated reserved oneof extensions required optional string bytes map bool double float int32 int64 uint32 uint64", next)
	case "go":
		return !token.IsKeyword(next) && next != "_" && next != "init" && token.IsExported(original) == token.IsExported(next)
	case "python":
		return !has("False None True and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield", next) && strings.HasPrefix(original, "_") == strings.HasPrefix(next, "_")
	case "rust", "cairo":
		return !has("as break const continue crate else enum extern false fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait true type unsafe use where while async await dyn abstract become box do final macro override priv typeof unsized virtual yield try", next)
	case "javascript", "typescript":
		return !has("await break case catch class const continue debugger default delete do else enum export extends false finally for function if implements import in instanceof interface let new null package private protected public return static super switch this throw true try typeof var void while with yield", next)
	case "c":
		a, _ := utf8.DecodeRuneInString(next)
		return !has("auto break case char const continue default do double else enum extern float for goto if inline int long register restrict return short signed sizeof static struct switch typedef union unsigned void volatile while", next) && unicode.IsLetter(a)
	}
	return true
}
func (u *unit) generated() bool {
	if u.file.Generated {
		return true
	}
	preamble := strings.ToLower(u.text[:min(len(u.text), 2048)])
	return strings.Contains(preamble, "@generated") || strings.Contains(preamble, "do not edit") || strings.Contains(preamble, "auto-generated")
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

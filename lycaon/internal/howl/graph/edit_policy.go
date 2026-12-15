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
	switch d.file.Lang {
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
func (d *document) generated() bool {
	if d.file.Generated {
		return true
	}
	preamble := strings.ToLower(d.text[:min(len(d.text), 2048)])
	return strings.Contains(preamble, "@generated") || strings.Contains(preamble, "do not edit") || strings.Contains(preamble, "auto-generated")
}
func (d *document) declarationName(i int) int {
	switch d.file.Lang {
	case "ocaml":
		if d.nodes[i].Kind == "value_definition" && d.first[i] > 0 {
			return d.field(d.first[i], "pattern")
		}

	case "commonlisp", "scheme":
		return d.first[i]
	case "clojure":
		return d.word(d.next[d.first[i]])
	case "julia":
		if d.nodes[i].Kind == "assignment" {
			return d.first[d.first[i]]
		}
	case "elixir":
		if args := d.next[d.first[i]]; args > 0 && d.first[args] > 0 {
			return d.first[d.first[args]]
		}
	}
	name := d.field(i, "name", "declarator", "function", "lhs", "pattern")
	if name < 0 && has("kotlin powershell", d.file.Lang) {
		name = d.first[i]
	}
	if name > 0 && d.nodes[name].Kind == "function_declarator" {
		return d.field(name, "declarator")
	}
	if name < 0 && d.file.Lang == "cairo" {
		return d.firstName(i)
	}
	return d.word(name)
}

func (d descriptor) labelEdits() bool {
	return d.scope == structural && has("anchor stage label_control local_traversal json_pointer namespace imported_message", d.construct)
}

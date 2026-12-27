package graph

import (
	"strings"
	"unicode"
)

func identifier(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for i, r := range s {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

// A restricted provider can prove a complete, closed set of direct calls
// without claiming completeness for a program using its dynamic features.
// Every admitted leaf is accounted for by an enclosing declaration, call,
// built-in type, literal or structural separator. New kinds fail closed.
func (d descriptor) direct() bool {
	return d.scope == specialized && d.construct != "range_selector"
}

func (d *document) directScope() bool {
	if !d.provider.direct() {
		return false
	}
	names := map[int]bool{}
	count := 0
	for _, b := range d.definitions {
		switch b.kind {
		case "module", "class":
			if b.index > 0 {
				j := d.unit.field(b.index, "name")
				names[j] = true
				if j > 0 && d.unit.nodes[j].Kind == "module_identity" {
					names[d.unit.field(j, "module")] = true
				}
			}
		case "tag":
			if d.unit.file.Lang != "vue" {
				return false
			}
		case "function":
			count++
			if b.at.node == 0 || !identifier(b.name) {
				return false
			}
			names[b.at.node] = true
			if has("java c_sharp apex groovy", d.unit.file.Lang) && !d.static(b) {
				return false
			}
			if d.unit.file.Lang == "lua" && !strings.HasPrefix(d.unit.raw(b.index), "local function") {
				return false
			}
		default:
			return false
		}
	}
	if count == 0 {
		return false
	}
	for i := range d.unit.nodes {
		if d.callSite(i) {
			name := d.unit.callName(i)
			if name <= 0 || !identifier(d.unit.raw(name)) || d.unit.raw(name) != d.unit.target(i) {
				return false
			}
			names[name] = true
		}
	}
	for i, n := range d.unit.nodes {
		if d.unit.first[i] != 0 {
			continue
		}
		if d.unit.directLeaf(i) {
			continue
		}
		if names[i] || has("numerical_address int number_literal number integer integer_literal decimal_integer_literal float num_literal int_literal decimal_lit", n.Kind) {
			continue
		}
		if has("operator", n.Kind) && has("<- =", d.unit.raw(i)) {
			continue
		}
		if has("static modifier modifiers storage_class_specifier visibility visibility_modifier state_mutability primitive_type builtintype integral_type type_identifier predefined_type type_specifier php_tag", n.Kind) && has("static public private internal pure int uint Integer Int u64 <?php <?hh", d.unit.raw(i)) {
			continue
		}
		if has("parameters parameter_list formal_parameters formal_parameter_list function_value_parameters function_parameters arguments argument_list value_arguments arg_list stub_expression params args", n.Kind) && strings.TrimSpace(d.unit.raw(i)) == "()" {
			continue
		}
		if has("command_name dotted_identifier name_access_chain expression qualified_identifier function", n.Kind) && names[n.Parent] {
			continue
		}
		if d.unit.file.Lang == "bash" && n.Kind == "null_command" || strings.TrimSpace(d.unit.raw(i)) == "" {
			continue
		}
		return false
	}
	return true
}

// Some grammars wrap the terminal in a command_name or name_access_chain.
func (u *unit) word(i int) int {
	for i > 0 && u.first[i] > 0 && u.next[u.first[i]] == 0 && u.nodes[u.first[i]].Start == u.nodes[i].Start && u.nodes[u.first[i]].End == u.nodes[i].End {
		i = u.first[i]
	}
	return i
}

func (u *unit) callName(i int) int {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" && u.nodes[i].Parent >= 0 {
		return u.first[u.nodes[i].Parent]
	}
	j := u.field(i, "function", "name", "command", "callee", "method", "target", "command_name")
	if j < 0 {
		j = u.first[i]
	}
	return u.word(j)
}

func (u *unit) functionBody(i int) int {
	if u.file.Lang == "dart" && u.next[i] > 0 && u.nodes[u.next[i]].Kind == "function_body" {
		return u.next[i]
	}
	switch u.file.Lang {
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" && u.first[i] > 0 {
			return u.field(u.first[i], "body")
		}

	case "julia", "commonlisp", "clojure", "scheme":
		for j := u.first[i]; j > 0; j = u.next[j] {
			if u.next[j] == 0 {
				if u.file.Lang == "scheme" && u.nodes[j].Kind == "list" && u.raw(u.first[j]) == "lambda" {
					for c := u.first[j]; c != 0; c = u.next[c] {
						if u.next[c] == 0 {
							return c
						}
					}
				}
				return j
			}
		}
	case "elixir":
		for c := i + 1; c < len(u.nodes) && u.nodes[c].Start < u.nodes[i].End; c++ {
			if u.nodes[c].Kind == "pair" && strings.TrimSpace(u.raw(u.field(c, "key"))) == "do:" {
				return u.field(c, "value")
			}
		}
	}
	if u.file.Lang == "r" {
		i = u.field(i, "rhs")
		if i < 0 {
			return -1
		}
	}
	if body := u.field(i, "body"); body > 0 {
		return body
	}
	for j := u.first[i]; j > 0; j = u.next[j] {
		if has("block script_block function_body body", u.nodes[j].Kind) {
			return j
		}
	}
	return -1
}

func (u *unit) directLeaf(i int) bool {
	n := u.nodes[i]
	switch u.file.Lang {
	case "vue":
		return n.Kind == "tag_name" && u.raw(i) == "script" || n.Kind == "attribute_name" && u.raw(i) == "setup"
	case "jsonnet":
		return n.Kind == "local"
	case "clojure", "commonlisp", "scheme":
		return has("list list_lit vec_lit", n.Kind) && has("() []", u.raw(i)) ||
			has("symbol sym_name sym_lit", n.Kind) && has("labels letrec defn lambda", u.raw(i)) || n.Kind == "num_lit"
	case "ocaml":
		return n.Kind == "unit" && u.raw(i) == "()"
	case "elixir":
		return n.Kind == "identifier" && has("defmodule def defp", u.raw(i)) || n.Kind == "alias" || n.Kind == "keyword" && strings.TrimSpace(u.raw(i)) == "do:"
	case "ql":
		return n.Kind == "predicate" || n.Kind == "compop" && u.raw(i) == "=" || n.Kind == "call_body" && u.raw(i) == "()"
	}
	return false
}

package graph

import "strings"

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
				j := d.field(b.index, "name")
				names[j] = true
				if j > 0 && d.nodes[j].Kind == "module_identity" {
					names[d.field(j, "module")] = true
				}
			}
		case "tag":
			if d.file.Lang != "vue" {
				return false
			}
		case "function":
			count++
			name := d.declarationName(b.index)
			if name <= 0 || d.raw(name) != b.name || !identifier(b.name) {
				return false
			}
			names[name] = true
			if has("java c_sharp apex groovy", d.file.Lang) && !d.static(b) {
				return false
			}
			if d.file.Lang == "lua" && !strings.HasPrefix(d.raw(b.index), "local function") {
				return false
			}
		default:
			return false
		}
	}
	if count == 0 {
		return false
	}
	for i := range d.nodes {
		if d.callSite(i) {
			name := d.callName(i)
			if name <= 0 || !identifier(d.raw(name)) || d.raw(name) != d.target(i) {
				return false
			}
			names[name] = true
		}
	}
	for i, n := range d.nodes {
		if d.first[i] != 0 {
			continue
		}
		if d.directLeaf(i) {
			continue
		}
		if names[i] || has("numerical_address int number_literal number integer integer_literal decimal_integer_literal float num_literal int_literal decimal_lit", n.Kind) {
			continue
		}
		if has("operator", n.Kind) && has("<- =", d.raw(i)) {
			continue
		}
		if has("static modifier modifiers storage_class_specifier visibility visibility_modifier state_mutability primitive_type builtintype integral_type type_identifier predefined_type type_specifier php_tag", n.Kind) && has("static public private internal pure int uint Integer Int u64 <?php <?hh", d.raw(i)) {
			continue
		}
		if has("parameters parameter_list formal_parameters formal_parameter_list function_value_parameters function_parameters arguments argument_list value_arguments arg_list stub_expression params args", n.Kind) && strings.TrimSpace(d.raw(i)) == "()" {
			continue
		}
		if has("command_name dotted_identifier name_access_chain expression qualified_identifier function", n.Kind) && names[n.Parent] {
			continue
		}
		if d.file.Lang == "bash" && n.Kind == "null_command" || strings.TrimSpace(d.raw(i)) == "" {
			continue
		}
		return false
	}
	return true
}

// Some grammars wrap the terminal in a command_name or name_access_chain.
func (d *document) word(i int) int {
	for i > 0 && d.first[i] > 0 && d.next[d.first[i]] == 0 && d.nodes[d.first[i]].Start == d.nodes[i].Start && d.nodes[d.first[i]].End == d.nodes[i].End {
		i = d.first[i]
	}
	return i
}

func (d *document) callName(i int) int {
	if d.file.Lang == "dart" && d.nodes[i].Kind == "selector" && d.nodes[i].Parent >= 0 {
		return d.first[d.nodes[i].Parent]
	}
	j := d.field(i, "function", "name", "command", "callee", "method", "target", "command_name")
	if j < 0 {
		j = d.first[i]
	}
	return d.word(j)
}

func (d *document) functionBody(i int) int {
	if d.file.Lang == "dart" && d.next[i] > 0 && d.nodes[d.next[i]].Kind == "function_body" {
		return d.next[i]
	}
	switch d.file.Lang {
	case "ocaml":
		if d.nodes[i].Kind == "value_definition" && d.first[i] > 0 {
			return d.field(d.first[i], "body")
		}

	case "julia", "commonlisp", "clojure", "scheme":
		for j := d.first[i]; j > 0; j = d.next[j] {
			if d.next[j] == 0 {
				if d.file.Lang == "scheme" && d.nodes[j].Kind == "list" && d.raw(d.first[j]) == "lambda" {
					for c := d.first[j]; c != 0; c = d.next[c] {
						if d.next[c] == 0 {
							return c
						}
					}
				}
				return j
			}
		}
	case "elixir":
		for c := i + 1; c < len(d.nodes) && d.nodes[c].Start < d.nodes[i].End; c++ {
			if d.nodes[c].Kind == "pair" && strings.TrimSpace(d.raw(d.field(c, "key"))) == "do:" {
				return d.field(c, "value")
			}
		}
	}
	if d.file.Lang == "r" {
		i = d.field(i, "rhs")
		if i < 0 {
			return -1
		}
	}
	if body := d.field(i, "body"); body > 0 {
		return body
	}
	for j := d.first[i]; j > 0; j = d.next[j] {
		if has("block script_block function_body body", d.nodes[j].Kind) {
			return j
		}
	}
	return -1
}

func (d *document) directLeaf(i int) bool {
	n := d.nodes[i]
	switch d.file.Lang {
	case "vue":
		return n.Kind == "tag_name" && d.raw(i) == "script" || n.Kind == "attribute_name" && d.raw(i) == "setup"
	case "jsonnet":
		return n.Kind == "local"
	case "clojure", "commonlisp", "scheme":
		return has("list list_lit vec_lit", n.Kind) && has("() []", d.raw(i)) ||
			has("symbol sym_name sym_lit", n.Kind) && has("labels letrec defn lambda", d.raw(i)) || n.Kind == "num_lit"
	case "ocaml":
		return n.Kind == "unit" && d.raw(i) == "()"
	case "elixir":
		return n.Kind == "identifier" && has("defmodule def defp", d.raw(i)) || n.Kind == "alias" || n.Kind == "keyword" && strings.TrimSpace(d.raw(i)) == "do:"
	case "ql":
		return n.Kind == "predicate" || n.Kind == "compop" && d.raw(i) == "=" || n.Kind == "call_body" && d.raw(i) == "()"
	}
	return false
}

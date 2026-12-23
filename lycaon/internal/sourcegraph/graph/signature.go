package graph

import "strings"

func (u *unit) params(i int) []int {
	switch u.file.Lang {
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" {
			i = u.first[i]
		}
		var result []int
		for c := u.first[i]; c > 0; c = u.next[c] {
			if u.nodes[c].Kind == "parameter" {
				result = append(result, c)
			}
		}
		return result
	case "swift", "ql", "solidity":
		var result []int
		for c := u.first[i]; c > 0; c = u.next[c] {
			if has("parameter varDecl", u.nodes[c].Kind) {
				result = append(result, c)
			}
		}
		return result
	case "cairo":
		if u.nodes[i].Kind == "function_item" {
			for c := u.first[i]; c > 0; c = u.next[c] {
				if u.nodes[c].Kind == "function" {
					i = c
					break
				}
			}
		}
	case "c", "cpp":
		if j := u.field(i, "declarator"); j > 0 {
			i = j
		}
	case "r":
		// The definition is the assignment of a function value.
		if u.nodes[i].Kind == "binary_operator" {
			if j := u.field(i, "rhs"); j > 0 && u.nodes[j].Kind == "function_definition" {
				i = j
			}
		}
	case "julia":
		// f(x) = body declares its parameters in the left-hand call.
		if head := u.first[i]; u.nodes[i].Kind == "assignment" && head > 0 && u.nodes[head].Kind == "call_expression" {
			return u.argumentNodes(head, "argument_list")
		}
	case "elixir":
		// def f(x) declares its parameters in the first argument call.
		if args := u.next[u.first[i]]; u.nodes[i].Kind == "call" && u.first[i] > 0 && args > 0 && u.first[args] > 0 && u.nodes[u.first[args]].Kind == "call" {
			return u.argumentNodes(u.first[args], "arguments")
		}
		return nil
	case "clojure":
		// (defn f [x] body) declares its parameters in the first vector.
		for c := u.first[i]; c > 0; c = u.next[c] {
			if u.nodes[c].Kind == "vec_lit" {
				return u.children(c)
			}
		}
		return nil
	}
	j := u.field(i, "parameters", "parameter")
	if j < 0 {
		for c := u.first[i]; c != 0; c = u.next[c] {
			if has("parameters parameter_list formal_parameters formal_parameter_list function_value_parameters function_parameters", u.nodes[c].Kind) {
				j = c
				break
			}
		}
	}
	if j < 0 {
		return nil
	}
	return u.children(j)
}

func (u *unit) argumentNodes(call int, kind string) []int {
	for c := u.first[call]; c > 0; c = u.next[c] {
		if u.nodes[c].Kind == kind {
			return u.children(c)
		}
	}
	return nil
}

// paramName is a parameter's own name when it has no named field: its
// first name child other than its type, or a QL variable name.
func (u *unit) paramName(p int) int {
	for c := u.first[p]; c > 0; c = u.next[c] {
		if u.nodes[c].Field != "type" && (isName(u.nodes[c].Kind) || u.nodes[c].Kind == "varName") {
			return c
		}
	}
	return -1
}

func (u *unit) paramShape(i int, kind string) paramShape {
	if kind != "function" {
		return paramShape{}
	}
	params := u.params(i)
	shape := paramShape{count: len(params)}
	switch u.file.Lang {
	case "swift":
		if len(params) > 0 {
			shape.labels = make([]string, len(params))
			for pos, p := range params {
				name := u.name(u.field(p, "external_name", "name"))
				if name == "_" {
					name = ""
				}
				shape.labels[pos] = strings.Clone(name)
			}
		}
	case "cpp":
		shape.literal, shape.exact = u.cppLiteralParams(i)
	}
	return shape
}

func (d *document) narrow(options []decl, args []int) []decl {
	if len(options) == 0 || len(options) > MaxCandidates {
		return options
	}
	switch d.unit.file.Lang {
	case "cpp":
		if len(options) > 1 {
			return d.literalOverload(options, args)
		}
	case "ql", "swift":
		var found []decl
		for _, dec := range options {
			if len(args) != dec.params.count {
				continue
			}
			ok := true
			if d.unit.file.Lang == "swift" {
				for pos, name := range dec.params.labels {
					actual := d.unit.name(d.unit.field(args[pos], "name"))
					if actual != name {
						ok = false
						break
					}
				}
			}
			if ok {
				found = append(found, dec)
			}
		}
		return found
	}
	return options
}

// A Dart invocation is a suffix in a sequence of assignable selectors.
// Only a literal head and plain member selectors have a static spelling.
func (u *unit) dartTarget(i int) string {
	p := u.nodes[i].Parent
	var target strings.Builder
	for j := u.first[p]; j != 0 && j != i; j = u.next[j] {
		if target.Len() > 1024 {
			return ""
		}
		switch u.nodes[j].Kind {
		case "identifier":
			target.Reset()
			target.WriteString(u.name(j))
		case "selector":
			if !strings.HasPrefix(u.raw(j), ".") {
				return ""
			}
			target.WriteString(u.name(j))
		default:
			target.Reset()
		}
	}
	return target.String()
}

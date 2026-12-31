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
	case "kotlin":
		// A default value stands beside its parameter, not in it.
		var result []int
		for c := u.first[i]; c > 0; c = u.next[c] {
			if u.nodes[c].Kind == "function_value_parameters" {
				for _, p := range u.children(c) {
					if u.nodes[p].Kind == "parameter" {
						result = append(result, p)
					}
				}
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
		i = u.cairoSignature(i)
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
		if head := u.shortHead(i); head > 0 {
			return u.argumentNodes(head, "argument_list")
		}
	case "elixir":
		// def f(x) declares its parameters in the first argument call.
		if head := elixirHeader(u, i); head > 0 && u.nodes[head].Kind == "call" {
			return u.argumentNodes(head, "arguments")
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

// shortHead is the left-hand call of f(x) = body, which declares its parameters.
func (u *unit) shortHead(i int) int {
	if head := u.first[i]; u.file.Lang == "julia" && u.nodes[i].Kind == "assignment" && head > 0 && u.nodes[head].Kind == "call_expression" {
		return head
	}
	return -1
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
	if kind != "function" && (kind != "macro" || u.file.Lang != "elixir") {
		return paramShape{}
	}
	params := u.params(i)
	shape := paramShape{count: len(params)}
	for pos, p := range params {
		if variadicOrSeparatorParam(u, p) {
			shape.special = pos + 1
			break
		}
	}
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
	case "elixir":
		head := elixirHeader(u, i)
		shape.exact = head > 0 && has("call identifier", u.nodes[head].Kind)
		for _, p := range params {
			if u.nodes[p].Kind == "binary_operator" && u.operator(p) == `\\` {
				shape.optional++
			}
		}
	}
	return shape
}

// elixirHeader is the name and parameters of a definition, without its guard.
func elixirHeader(u *unit, i int) int {
	if u.nodes[i].Kind != "call" || u.first[i] == 0 {
		return -1
	}
	args := u.next[u.first[i]]
	if args == 0 || u.first[args] == 0 {
		return -1
	}
	head := u.first[args]
	if u.nodes[head].Kind == "binary_operator" && u.operator(head) == "when" {
		head = u.first[head]
	}
	return head
}

// operator is the text between the two operands of a binary node.
func (u *unit) operator(i int) string {
	left := u.first[i]
	if left == 0 || u.next[left] == 0 {
		return ""
	}
	return strings.TrimSpace(u.text[u.nodes[left].End:u.nodes[u.next[left]].Start])
}

// elixirArity counts what a call passes: its arguments, a value piped into it
// and a block.
func elixirArity(u *unit, i int, args []int) int {
	count := len(args)
	for c := u.first[i]; c != 0; c = u.next[c] {
		if u.nodes[c].Kind == "do_block" {
			count++
		}
	}
	p := u.nodes[i].Parent
	if p > 0 && u.nodes[p].Kind == "binary_operator" && u.first[p] != i && u.operator(p) == "|>" {
		count++
	}
	return count
}

func (d *document) narrow(i int, options []decl, args []int) []decl {
	if len(options) == 0 {
		return options
	}
	return narrowDecls(d.unit.file.Lang, options, d.unit.argShape(i, args))
}

// A Dart invocation is a suffix in a sequence of assignable selectors.
// Only a literal head and plain member selectors have a static spelling.
func dartTarget(u *unit, i int) string {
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

func (u *unit) cairoSignature(i int) int {
	if u.nodes[i].Kind == "function_item" {
		for c := u.first[i]; c > 0; c = u.next[c] {
			if u.nodes[c].Kind == "function" {
				return c
			}
		}
	}
	return i
}

package graph

import "github.com/lycaon/lycaon/internal/sourcegraph/relation"

func (u *unit) args(i int) []int {
	if u.file.Lang == "ocaml" {
		var result []int
		for j := u.first[i]; j != 0; j = u.next[j] {
			if u.nodes[j].Field == "argument" {
				result = append(result, j)
			}
		}
		return result
	}
	j := u.field(i, "arguments", "argument_list", "value_arguments")
	if j < 0 {
		for c := u.first[i]; c != 0; c = u.next[c] {
			if has("call_suffix argument_part", u.nodes[c].Kind) && u.first[c] > 0 && has("value_arguments arguments", u.nodes[u.first[c]].Kind) {
				j = u.first[c]
				break
			}
			if has("arguments argument_list value_arguments args call_body", u.nodes[c].Kind) {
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

func (d *document) slots(i int) {
	switch d.unit.file.Lang {
	case "python":
		pythonWrite(d, i)
	case "go":
		goLocals(d, i)
	}
	n := d.unit.nodes[i]
	enclosing := d.owner[i]
	if b, ok := d.definitions[i]; ok && b.kind == "function" {
		if params := d.unit.params(i); len(params) != 0 {
			for position, p := range params {
				name := d.unit.name(p)
				if !isName(d.unit.nodes[p].Kind) {
					name = d.unit.name(d.unit.field(p, "name", "pattern", "declarator"))
					if name == "" {
						name = d.unit.name(d.unit.paramName(p))
					}
				}
				if name != "" && d.unit.file.Lang != "go" {
					d.links.mask(d.scope[p], p, name)
				}
				d.analysis.emit("parameters", d.ids[p], d.ids[i], int64(position), nullable(name))
			}
			d.parameters[i] = params
		}
	}
	if has("return_statement return_expression return", n.Kind) && enclosing != 0 {
		slot := 0
		for _, value := range d.unit.children(i) {
			if d.unit.nodes[value].Kind == "expression_list" {
				for _, expr := range d.unit.children(value) {
					d.returnValue(enclosing, expr, slot, false)
					slot++
				}
			} else {
				d.returnValue(enclosing, value, slot, false)
				slot++
			}
		}
	}
	if d.callSite(i) && enclosing != 0 {
		_, use := d.result(i)
		if use == "implicit" {
			d.returnValue(enclosing, i, 0, true)
		}
	}
	// A jsonnet local without parameters binds a value.
	if d.unit.file.Lang == "jsonnet" && n.Kind == "bind" && d.unit.field(i, "function") < 0 {
		if j := d.unit.first[i]; j > 0 && d.unit.nodes[j].Kind == "id" {
			d.links.mask(d.scope[j], j, d.unit.name(j))
		}
	}
	if d.unit.file.Lang == "lua" && n.Kind == "variable_list" {
		for j := d.unit.first[i]; j > 0; j = d.unit.next[j] {
			if isName(d.unit.nodes[j].Kind) {
				d.links.mask(d.scope[j], j, d.unit.name(j))
			}
		}
	}
	if d.unit.file.Lang != "go" && assignment(n.Kind) && !webRequires(d.unit, i) {
		j := d.unit.field(i, "left", "name", "pattern")
		if j < 0 {
			return
		}
		if isName(d.unit.nodes[j].Kind) {
			d.links.mask(d.scope[j], j, d.unit.name(j))
		} else if has("expression_list pattern_list tuple_pattern", d.unit.nodes[j].Kind) {
			for c := d.unit.first[j]; c > 0; c = d.unit.next[c] {
				if isName(d.unit.nodes[c].Kind) {
					d.links.mask(d.scope[c], c, d.unit.name(c))
				}
			}
		}
	}
}

func assignment(kind string) bool {
	return has("assignment assignment_expression short_var_declaration variable_declarator assignment_statement let_declaration var_spec", kind)
}

func (d *document) returnValue(enclosing, value, slot int, implicit bool) {
	d.returns[enclosing] = append(d.returns[enclosing], value)
	d.analysis.emit("returns", d.ids[value], d.ids[enclosing], d.ids[value], int64(slot), bit(implicit))
}

// variadicOrSeparatorParam reports whether parameter p can capture multiple
// arguments, redirects following arguments by keyword, or acts as a parameter
// separator so positional mapping cannot continue past it.
func variadicOrSeparatorParam(u *unit, p int) bool {
	if has("list_splat_pattern dictionary_splat_pattern keyword_separator positional_separator "+
		"variadic_parameter_declaration variadic_parameter rest_pattern rest_parameter "+
		"splat_parameter hash_splat_parameter spread_parameter vararg_expression dots", u.nodes[p].Kind) {
		return true
	}
	for c := u.first[p]; c != 0; c = u.next[c] {
		if has("rest_pattern list_splat_pattern dictionary_splat_pattern variadic_parameter", u.nodes[c].Kind) {
			return true
		}
	}
	return false
}

// mappedArgs checks the same signature for a local declaration and one
// whose file lies outside a prefix. Only the former has parameter nodes.
func (d *document) mappedArgs(i int, dec decl, args []int) (int, bool) {
	shape := dec.params
	if dec.kind != "function" {
		shape = paramShape{}
	}
	fixed := shape.count
	if shape.special != 0 {
		fixed = shape.special - 1
	} else if len(args) != shape.count {
		fixed = 0
	}
	for pos, j := range args[:min(fixed, len(args))] {
		if has("keyword_argument splat_argument list_splat dictionary_splat spread_element", d.unit.nodes[j].Kind) {
			fixed = pos
			break
		}
	}
	complete := shape.special == 0 && len(args) == shape.count && fixed == len(args)
	if !complete {
		d.gap(i, "arguments", "argument_mapping")
		d.gap(i, "edges", "argument_mapping")
	}
	return fixed, complete
}

func (d *document) connect(i int, b binding, args []int, fixed int, complete bool) {
	r := d.analysis
	params := b.doc.parameters[b.index]
	for pos, j := range args {
		var param any
		if pos < fixed {
			param = b.doc.ids[params[pos]]
			r.emit("edges", d.ids[j], param, relation.EdgeArgument, "proven", d.ids[i])
		}
		r.emit("arguments", d.ids[i], int64(pos), d.ids[j], param)
	}
	if !r.request["edges"] {
		return
	}
	for _, ret := range b.doc.returns[b.index] {
		if !d.flowAdmit(i) {
			return
		}
		if complete && d.incompatibleCase(b, args, ret) {
			continue
		}
		r.emit("edges", b.doc.ids[ret], d.ids[i], relation.EdgeResult, "possible", d.ids[i])
	}
}

func (pass *flowPass) flow(i int) {
	d := pass.doc
	n := d.unit.nodes[i]
	if n.Parent < 0 {
		return
	}
	if n.Kind == "defer_statement" && d.owner[i] != 0 {
		for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
			d.edge(j, d.owner[i], relation.EdgeEffect, "possible")
		}
		d.gap(i, "edges", "deferred_effect")
	}
	if assignment(n.Kind) {
		from, to := d.unit.field(i, "right", "value"), d.unit.field(i, "left", "name", "pattern")
		if from >= 0 && to >= 0 {
			d.edge(from, to, relation.EdgeValue, "proven")
			if b, _ := pass.versionChoice(to); b.arm > 0 {
				if cond := d.unit.field(b.condition, "condition"); cond > 0 {
					d.edge(cond, to, relation.EdgeControl, "possible")
				}
			}
			if !isName(d.unit.nodes[to].Kind) {
				d.edge(from, to, relation.EdgeEffect, "possible")
				d.gap(to, "edges", "unknown_writer")
			}
		}
	}
	if has("binary_operator binary_expression unary_expression parenthesized_expression expression_list string_interpolation", n.Kind) {
		for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
			d.edge(j, i, relation.EdgeValue, "proven")
		}
	}
	if has("if_statement if_expression conditional_expression while_statement", n.Kind) {
		cond := d.unit.field(i, "condition", "predicate")
		if cond >= 0 {
			for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
				if j != cond {
					d.edge(cond, j, relation.EdgeControl, "possible")
				}
			}
		}
	}
	if !isName(n.Kind) || has("name field attribute property", n.Field) {
		return
	}
	if parent := d.unit.nodes[n.Parent]; assignment(parent.Kind) && has("left pattern", n.Field) {
		return
	}
	pass.reaches(i, d.unit.name(i))
}

// Calls with many possible returns and branch joins can otherwise form a
// quadratic cross product. The reserved projection admits one such link per
// syntax node, amortized across this document, with a visible cut.
func (d *document) flowAdmit(i int) bool {
	if d.flowRemaining == 0 {
		d.gap(i, "edges", "dependency_limit")
		return false
	}
	d.flowRemaining--
	return true
}

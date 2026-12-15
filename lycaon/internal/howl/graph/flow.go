package graph

import (
	"database/sql/driver"
)

func (d *document) args(i int) []int {
	if d.file.Lang == "ocaml" {
		var result []int
		for j := d.first[i]; j != 0; j = d.next[j] {
			if d.nodes[j].Field == "argument" {
				result = append(result, j)
			}
		}
		return result
	}
	j := d.field(i, "arguments", "argument_list", "value_arguments")
	if j < 0 {
		for c := d.first[i]; c != 0; c = d.next[c] {
			if has("call_suffix argument_part", d.nodes[c].Kind) && d.first[c] > 0 && has("value_arguments arguments", d.nodes[d.first[c]].Kind) {
				j = d.first[c]
				break
			}
			if has("arguments argument_list value_arguments args call_body", d.nodes[c].Kind) {
				j = c
				break
			}
		}
	}
	if j < 0 {
		return nil
	}
	return d.children(j)
}

func (d *document) slots(i int) {
	n := d.nodes[i]
	owner := d.owner[i]
	if b, ok := d.definitions[i]; ok && b.kind == "function" {
		if params := d.params(i); len(params) != 0 {
			for position, p := range params {
				name := d.name(p)
				if !isName(d.nodes[p].Kind) {
					name = d.name(d.field(p, "name", "pattern", "declarator"))
					if name == "" && d.file.Lang == "cairo" && d.nodes[p].Kind == "parameter" {
						name = d.name(d.firstName(p))
					}
				}
				if name != "" {
					d.mask(p, name)
				}
				d.analysis.emit("parameters", d.ids[p], d.ids[i], int64(position), nullable(name))
			}
			d.parameters[i] = params
		}
	}
	if has("return_statement return_expression return", n.Kind) && owner != 0 {
		slot := 0
		for _, value := range d.children(i) {
			if d.nodes[value].Kind == "expression_list" {
				for _, expr := range d.children(value) {
					d.returnValue(owner, expr, slot, false)
					slot++
				}
			} else {
				d.returnValue(owner, value, slot, false)
				slot++
			}
		}
	}
	if d.callSite(i) && owner != 0 {
		_, use := d.result(i)
		if use == "implicit" {
			d.returnValue(owner, i, 0, true)
		}
	}
	if d.file.Lang == "lua" && n.Kind == "variable_list" {
		for j := d.first[i]; j > 0; j = d.next[j] {
			if isName(d.nodes[j].Kind) {
				d.mask(j, d.name(j))
			}
		}
	}
	if assignment(n.Kind) {
		j := d.field(i, "left", "name", "pattern")
		if j < 0 {
			return
		}
		if isName(d.nodes[j].Kind) {
			d.mask(j, d.name(j))
		} else if has("expression_list pattern_list tuple_pattern", d.nodes[j].Kind) {
			for c := d.first[j]; c > 0; c = d.next[c] {
				if isName(d.nodes[c].Kind) {
					d.mask(c, d.name(c))
				}
			}
		}
	}
}

func assignment(kind string) bool {
	return has("assignment assignment_expression short_var_declaration variable_declarator assignment_statement let_declaration var_spec", kind)
}

func (d *document) returnValue(owner, value, slot int, implicit bool) {
	d.returns[owner] = append(d.returns[owner], value)
	d.analysis.emit("returns", d.ids[value], d.ids[owner], d.ids[value], int64(slot), bit(implicit))
}

func (d *document) connect(i int, b binding, args []int) {
	r := d.analysis
	params := b.doc.parameters[b.index]
	invalidMapping := len(args) != len(params)
	for pos, j := range args {
		var param driver.Value
		if len(args) == len(params) && !has("keyword_argument splat_argument list_splat dictionary_splat", d.nodes[j].Kind) {
			param = b.doc.ids[params[pos]]
			r.emit("edges", d.ids[j], param, "argument", "proven", d.ids[i])
		} else {
			invalidMapping = true
		}
		r.emit("arguments", d.ids[i], int64(pos), d.ids[j], param)
	}
	if invalidMapping {
		d.gap(i, "arguments", "argument_mapping")
		d.gap(i, "edges", "argument_mapping")
	}
	if !r.request["edges"] {
		return
	}
	for _, ret := range b.doc.returns[b.index] {
		if !d.flowAdmit(i) {
			return
		}
		if !invalidMapping && d.incompatibleCase(b, args, ret) {
			continue
		}
		r.emit("edges", b.doc.ids[ret], d.ids[i], "result", "possible", d.ids[i])
	}
}

func (d *document) flow(i int) {
	n := d.nodes[i]
	if n.Parent < 0 {
		return
	}
	if n.Kind == "defer_statement" && d.owner[i] != 0 {
		for j := d.first[i]; j != 0; j = d.next[j] {
			d.edge(j, d.owner[i], "effect", "possible")
		}
		d.gap(i, "edges", "deferred_effect")
	}
	if assignment(n.Kind) {
		from, to := d.field(i, "right", "value"), d.field(i, "left", "name", "pattern")
		if from >= 0 && to >= 0 {
			d.edge(from, to, "value", "proven")
			if b, _ := d.versionChoice(to); b.arm > 0 {
				if cond := d.field(b.condition, "condition"); cond > 0 {
					d.edge(cond, to, "control", "possible")
				}
			}
			if !isName(d.nodes[to].Kind) {
				d.edge(from, to, "effect", "possible")
				d.gap(to, "edges", "unknown_writer")
			}
		}
	}
	if has("binary_operator binary_expression unary_expression parenthesized_expression expression_list string_interpolation", n.Kind) {
		for j := d.first[i]; j != 0; j = d.next[j] {
			d.edge(j, i, "value", "proven")
		}
	}
	if has("if_statement if_expression conditional_expression while_statement", n.Kind) {
		cond := d.field(i, "condition", "predicate")
		if cond >= 0 {
			for j := d.first[i]; j != 0; j = d.next[j] {
				if j != cond {
					d.edge(cond, j, "control", "possible")
				}
			}
		}
	}
	if !isName(n.Kind) || has("name field attribute property", n.Field) {
		return
	}
	if parent := d.nodes[n.Parent]; assignment(parent.Kind) && has("left pattern", n.Field) {
		return
	}
	d.reaches(i, d.name(i))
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

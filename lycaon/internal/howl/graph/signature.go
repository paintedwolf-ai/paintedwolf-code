package graph

import "strings"

func (d *document) params(i int) []int {
	switch d.file.Lang {
	case "ocaml":
		if d.nodes[i].Kind == "value_definition" {
			i = d.first[i]
		}
		var result []int
		for c := d.first[i]; c > 0; c = d.next[c] {
			if d.nodes[c].Kind == "parameter" {
				result = append(result, c)
			}
		}
		return result
	case "swift", "ql", "solidity", "cairo":
		var result []int
		for c := d.first[i]; c > 0; c = d.next[c] {
			if has("parameter varDecl", d.nodes[c].Kind) {
				result = append(result, c)
			}
		}
		return result
	case "c", "cpp":
		if j := d.field(i, "declarator"); j > 0 {
			i = j
		}
	}
	j := d.field(i, "parameters", "parameter")
	if j < 0 {
		for c := d.first[i]; c != 0; c = d.next[c] {
			if has("parameters parameter_list formal_parameters formal_parameter_list function_value_parameters function_parameters", d.nodes[c].Kind) {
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

func (d *document) narrow(options []binding, args []int) []binding {
	if len(options) == 0 || len(options) > MaxCandidates {
		return options
	}
	switch d.file.Lang {
	case "cpp":
		if len(options) > 1 {
			return d.literalOverload(options, args)
		}
	case "ql", "swift":
		var found []binding
		for _, b := range options {
			params := b.doc.parameters[b.index]
			if len(args) != len(params) {
				continue
			}
			ok := true
			if d.file.Lang == "swift" {
				for pos, p := range params {
					name := b.doc.name(b.doc.field(p, "external_name", "name"))
					actual := d.name(d.field(args[pos], "name"))
					if name == "_" {
						name = ""
					}
					if actual != name {
						ok = false
						break
					}
				}
			}
			if ok {
				found = append(found, b)
			}
		}
		return found
	}
	return options
}

// A Dart invocation is a suffix in a sequence of assignable selectors.
// Only a literal head and plain member selectors have a static spelling.
func (d *document) dartTarget(i int) string {
	p := d.nodes[i].Parent
	var target strings.Builder
	for j := d.first[p]; j != 0 && j != i; j = d.next[j] {
		if target.Len() > 1024 {
			return ""
		}
		switch d.nodes[j].Kind {
		case "identifier":
			target.Reset()
			target.WriteString(d.name(j))
		case "selector":
			if !strings.HasPrefix(d.raw(j), ".") {
				return ""
			}
			target.WriteString(d.name(j))
		default:
			target.Reset()
		}
	}
	return target.String()
}

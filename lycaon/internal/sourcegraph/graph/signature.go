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
	case "swift", "ql", "solidity", "cairo":
		var result []int
		for c := u.first[i]; c > 0; c = u.next[c] {
			if has("parameter varDecl", u.nodes[c].Kind) {
				result = append(result, c)
			}
		}
		return result
	case "c", "cpp":
		if j := u.field(i, "declarator"); j > 0 {
			i = j
		}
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

func (d *document) narrow(options []binding, args []int) []binding {
	if len(options) == 0 || len(options) > MaxCandidates {
		return options
	}
	switch d.unit.file.Lang {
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
			if d.unit.file.Lang == "swift" {
				for pos, p := range params {
					name := b.doc.unit.name(b.doc.unit.field(p, "external_name", "name"))
					actual := d.unit.name(d.unit.field(args[pos], "name"))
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

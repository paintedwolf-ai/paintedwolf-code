package graph

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Called only for references crossing an import boundary.
func (b binding) exported() bool {
	d := b.doc
	switch d.unit.file.Lang {
	case "python":
		// An assignment or another import can replace this binding before
		// the importer reads it, even when the original definition is unique.
		k := symbol{d.owner[b.index], b.name}
		_, competing := d.imports[k]
		_, wildcard := d.imports[symbol{k.scope, "*"}]
		return !competing && !wildcard && !d.pyWrites[k] && len(d.masks[k]) == 0
	case "go":
		r, _ := utf8.DecodeRuneInString(b.name)
		return unicode.IsUpper(r) && d.unit.nodes[b.index].Kind != "method_declaration"
	case "cairo":
		for c := d.unit.first[b.index]; c > 0; c = d.unit.next[c] {
			if d.unit.nodes[c].Kind == "visibility_modifier" {
				return d.unit.first[c] == 0 && strings.TrimSpace(d.unit.raw(c)) == "pub"
			}
		}
		return false
	case "rust":
		return strings.HasPrefix(strings.TrimSpace(d.unit.raw(b.index)), "pub ")
	case "typescript", "javascript":
		parent := d.unit.nodes[b.index].Parent
		return parent >= 0 && d.unit.nodes[parent].Kind == "export_statement" && !strings.HasPrefix(d.unit.raw(parent), "export default")
	}
	return true
}

// Accept only exact, unqualified scalar signature matches. Deduced, default,
// converted, template and variadic forms cannot prove a unique overload.
func (d *document) literalOverload(options []binding, args []int) []binding {
	if len(args) == 0 {
		return options
	}
	var types []string
	for _, i := range args {
		if d.unit.nodes[i].Kind != "number_literal" {
			return options
		}
		literal := d.unit.raw(i)
		if _, err := strconv.ParseInt(literal, 10, 32); err == nil {
			types = append(types, "int")
			continue
		}
		if _, err := strconv.ParseFloat(literal, 64); err == nil && strings.Contains(literal, ".") {
			types = append(types, "double")
			continue
		}
		return options
	}
	var found []binding
	for _, b := range options {
		if b.doc.unit.ancestor(b.index, "template_declaration") >= 0 {
			return options
		}
		declarator := b.doc.unit.field(b.index, "declarator")
		if declarator < 0 {
			return options
		}
		params := b.doc.unit.field(declarator, "parameters")
		if params < 0 || strings.Contains(b.doc.unit.raw(params), "...") {
			return options
		}
		slots := b.doc.unit.children(params)
		if len(slots) != len(args) {
			return options
		}
		exact := true
		for pos, slot := range slots {
			if b.doc.unit.nodes[slot].Kind != "parameter_declaration" {
				return options
			}
			kind := b.doc.unit.field(slot, "type")
			if kind < 0 || !has("int double", b.doc.unit.raw(kind)) {
				return options
			}
			for child := b.doc.unit.first[slot]; child > 0; child = b.doc.unit.next[child] {
				if child != kind && b.doc.unit.nodes[child].Kind != "identifier" {
					return options
				}
			}
			exact = exact && types[pos] == b.doc.unit.raw(kind)
		}
		if exact {
			found = append(found, b)
		}
	}
	if len(found) == 0 {
		return options
	}
	return found
}

func (d *document) component(i int, b binding) {
	parent := d.unit.nodes[i].Parent
	if parent < 0 || d.unit.nodes[parent].Kind != "component_declaration_statement" || b.doc.unit.nodes[b.index].Kind != "template_definition" {
		return
	}
	if d.components == nil {
		d.components = map[symbol][]binding{}
	}
	name := d.unit.name(d.unit.field(parent, "name"))
	key := symbol{d.owner[i], name}
	d.components[key] = append(d.components[key], b)
}

func (d *document) signal(i int) {
	if d.signals == nil {
		d.signals = map[symbol][]int{}
	}
	for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
		if d.unit.nodes[j].Kind == "signal_visibility" && d.unit.raw(j) == "input" {
			name := d.unit.field(i, "name")
			if name < 0 {
				return
			}
			key := symbol{d.owner[i], d.unit.name(name)}
			d.signals[key] = append(d.signals[key], name)
		}
	}
}

func (d *document) wire(i int) {
	obj, field := d.unit.field(i, "object"), d.unit.field(i, "property")
	if obj < 0 || field < 0 {
		return
	}
	comps := d.components[symbol{d.owner[i], d.unit.name(obj)}]
	if len(comps) != 1 {
		return
	}
	b := comps[0]
	key := symbol{b.index, d.unit.name(field)}
	signals := b.doc.signals[key]
	if len(signals) == 1 {
		d.link(field, b.doc, signals[0], key.name)
	} else {
		d.link(field, d, -1, key.name)
	}
}

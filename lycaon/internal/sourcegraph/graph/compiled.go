package graph

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// staticExported reports whether a declaration is exported using only the
// declaring file's syntax. Python exports are finalized after imports and
// writes are collected.
func (u *unit) staticExported(i int, name string) bool {
	switch u.file.Lang {
	case "go":
		r, _ := utf8.DecodeRuneInString(name)
		return unicode.IsUpper(r) && u.nodes[i].Kind != "method_declaration"
	case "cairo":
		for c := u.first[i]; c > 0; c = u.next[c] {
			if u.nodes[c].Kind == "visibility_modifier" {
				return u.first[c] == 0 && strings.TrimSpace(u.raw(c)) == "pub"
			}
		}
		return false
	case "rust":
		return strings.HasPrefix(strings.TrimSpace(u.raw(i)), "pub ")
	case "typescript", "javascript":
		parent := u.nodes[i].Parent
		return parent >= 0 && u.nodes[parent].Kind == "export_statement" && !strings.HasPrefix(u.raw(parent), "export default")
	}
	return true
}

func (d *document) finalizePythonExports() {
	for i, dec := range d.decls {
		if i == 0 {
			continue
		}
		k := symbol{d.owner[i], dec.name}
		_, competing := d.imports[k]
		_, wildcard := d.imports[symbol{k.scope, "*"}]
		dec.exported = !competing && !wildcard && !d.pyWrites[k] && len(d.masks[k]) == 0
		d.decls[i] = dec
	}
}

func (u *unit) cppLiteralParams(i int) ([]string, bool) {
	if u.ancestor(i, "template_declaration") >= 0 {
		return nil, false
	}
	declarator := u.field(i, "declarator")
	if declarator < 0 {
		return nil, false
	}
	params := u.field(declarator, "parameters")
	if params < 0 || strings.Contains(u.raw(params), "...") {
		return nil, false
	}
	slots := u.children(params)
	types := make([]string, len(slots))
	for pos, slot := range slots {
		if u.nodes[slot].Kind != "parameter_declaration" {
			return nil, false
		}
		kind := u.field(slot, "type")
		if kind < 0 || !has("int double", u.raw(kind)) {
			return nil, false
		}
		for child := u.first[slot]; child > 0; child = u.next[child] {
			if child != kind && u.nodes[child].Kind != "identifier" {
				return nil, false
			}
		}
		types[pos] = strings.Clone(u.raw(kind))
	}
	return types, true
}

// Accept only exact, unqualified scalar signature matches. Deduced, default,
// converted, template and variadic forms cannot prove a unique overload.
func (d *document) literalOverload(options []decl, args []int) []decl {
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
	var found []decl
	for _, dec := range options {
		if !dec.params.exact || len(dec.params.literal) != len(args) {
			return options
		}
		exact := true
		for pos, want := range dec.params.literal {
			exact = exact && types[pos] == want
		}
		if exact {
			found = append(found, dec)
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

package graph

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// staticExported reports whether a declaration is exported using only the
// declaring file's syntax.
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
		if u.nodes[i].Kind == "macro_definition" {
			return u.rustMacroExported(i, name)
		}
		text := strings.TrimSpace(u.raw(i))
		return strings.HasPrefix(text, "pub ") || strings.HasPrefix(text, "pub(") && !strings.HasPrefix(text, "pub(self)")
	case "typescript", "javascript":
		return u.webExported(i)
	}
	return true
}

// finalizeExports settles what a module exports once all of its imports and
// writes are known.
func (d *document) finalizeExports() {
	switch d.unit.file.Lang {
	case "python":
		d.finalizePythonExports()
	case "javascript", "typescript":
		d.finalizeWebExports()
	}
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
	// A name that a module imports can be imported from it in turn.
	for k, imp := range d.imports {
		if k.scope != 0 || imp.name == "" || k.name == "*" {
			continue
		}
		imp.invalid = imp.invalid || len(d.symbols[k]) > 0 || d.pyWrites[k] || len(d.masks[k]) > 0
		d.forward(imp.node, k.name, imp)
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

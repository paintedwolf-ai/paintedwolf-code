package graph

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func (u *unit) reach(i int, name string) string {
	switch u.file.Lang {
	case "go":
		r, _ := utf8.DecodeRuneInString(name)
		if !unicode.IsUpper(r) || u.nodes[i].Kind == "method_declaration" {
			return ""
		}
	case "rust", "cairo":
		if u.nodes[i].Kind == "macro_definition" {
			return rustMacroReach(u, i, name)
		}
		return u.crateReach(i)
	case "typescript", "tsx", "javascript":
		if !webExported(u, i) {
			return ""
		}
	}
	return publicReach
}

// finalizeExports settles what a module exports once all of its imports and
// writes are known.
func (d *document) finalizeExports() {
	switch {
	case d.unit.file.Lang == "python":
		d.finalizePythonExports()
	case has(webLanguages, d.unit.file.Lang):
		finalizeWebExports(d)
	}
}

func (d *document) finalizePythonExports() {
	for i, dec := range d.decls {
		if i == 0 {
			continue
		}
		k := symbol{d.scope[i], dec.name}
		_, competing := d.links.imports[k]
		_, wildcard := d.links.imports[symbol{k.scope, "*"}]
		if competing || wildcard || d.pyWrites[k] || len(d.links.masks[k]) > 0 {
			dec.reach = ""
		}
		d.decls[i] = dec
	}
	// A name that a module imports can be imported from it in turn.
	for k, imp := range d.links.imports {
		if k.scope != 0 || imp.name == "" || k.name == "*" {
			continue
		}
		imp.invalid = imp.invalid || len(d.symbols[k]) > 0 || d.pyWrites[k] || len(d.links.masks[k]) > 0
		d.links.forward(d.owner[imp.node], k.name, imp)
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

// circuit holds what a Circom document wires together: the components in each
// scope and the input signals of each template.
type circuit struct {
	doc        *document
	components map[symbol][]binding
	signals    map[symbol][]int
}

func (c *circuit) component(i int, b binding) {
	d := c.doc
	parent := d.unit.nodes[i].Parent
	if parent < 0 || d.unit.nodes[parent].Kind != "component_declaration_statement" || b.doc.unit.nodes[b.index].Kind != "template_definition" {
		return
	}
	if c.components == nil {
		c.components = map[symbol][]binding{}
	}
	name := d.unit.name(d.unit.field(parent, "name"))
	key := symbol{d.scope[i], name}
	c.components[key] = append(c.components[key], b)
}

func (c *circuit) signal(i int) {
	d := c.doc
	if c.signals == nil {
		c.signals = map[symbol][]int{}
	}
	for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
		if d.unit.nodes[j].Kind == "signal_visibility" && d.unit.raw(j) == "input" {
			name := d.unit.field(i, "name")
			if name < 0 {
				return
			}
			key := symbol{d.scope[i], d.unit.name(name)}
			c.signals[key] = append(c.signals[key], name)
		}
	}
}

func (c *circuit) wire(i int) {
	d := c.doc
	obj, field := d.unit.field(i, "object"), d.unit.field(i, "property")
	if obj < 0 || field < 0 {
		return
	}
	comps := c.components[symbol{d.scope[i], d.unit.name(obj)}]
	if len(comps) != 1 {
		return
	}
	b := comps[0]
	key := symbol{b.index, d.unit.name(field)}
	signals := b.doc.circuit.signals[key]
	if len(signals) == 1 {
		d.link(field, b.doc, signals[0], key.name)
	} else {
		d.link(field, d, -1, key.name)
	}
}

package graph

import "strings"

// A Java private static method's lexical scope ends at its enclosing
// top-level class, including nested classes. Unlike a file-wide coverage
// claim, this proof visits every spelling in that scope and checks that
// each is an indexed declaration or a uniquely bound direct call. Imports
// and other methods may be unresolvable if disjoint from that spelling.
func (q *selection) privateTarget(a *analysis, b binding) bool {
	if b.doc == nil || b.doc.unit.file.Lang != "java" || b.kind != "function" || len(a.omissions) != 0 {
		return false
	}
	d := b.doc
	owner := d.owner[b.index]
	if owner <= 0 || d.unit.nodes[owner].Kind != "class_declaration" || d.unit.nodes[owner].Parent != 0 || !d.decls[b.index].static {
		return false
	}
	name := d.unit.declarationName(b.index)
	if name <= 0 || d.unit.nodes[name].Start < d.unit.nodes[b.index].Start || !has(d.unit.text[d.unit.nodes[b.index].Start:d.unit.nodes[name].Start], "private") {
		return false
	}
	if len(d.symbols[symbol{owner, b.name}]) != 1 {
		return false
	}
	proven := map[int]bool{name: true}
	for id, target := range q.calls {
		if target.id() != b.id() {
			continue
		}
		site := q.nodes[id]
		if site.doc != d {
			return false
		}
		j := d.unit.callName(site.index)
		if j <= 0 || d.unit.raw(j) != b.name || d.unit.target(site.index) != b.name {
			return false
		}
		proven[j] = true
	}
	for i, n := range d.unit.nodes {
		if i == 0 || d.unit.first[i] != 0 {
			continue
		}
		raw := d.unit.raw(i)
		// A reflection lookup or escaped token can evade a direct-name proof.
		if strings.Contains(raw, "\\u") || has("getMethod getDeclaredMethod getMethods getDeclaredMethods findStatic", raw) {
			return false
		}
		if n.Kind == "string_fragment" && strings.Contains(raw, b.name) {
			return false
		}
		if raw == b.name && !proven[i] {
			return false
		}
	}
	return true
}

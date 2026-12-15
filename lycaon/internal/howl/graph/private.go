package graph

import "strings"

// A Java private static method's lexical scope ends at its enclosing
// top-level class, including nested classes. Unlike a file-wide coverage
// claim, this proof visits every spelling in that scope and checks that
// each is an indexed declaration or a uniquely bound direct call. Imports
// and other methods may be unresolvable if disjoint from that spelling.
func (q *selection) privateTarget(a *analysis, b binding) bool {
	if b.doc == nil || b.doc.file.Lang != "java" || b.kind != "function" || len(a.omissions) != 0 {
		return false
	}
	d := b.doc
	owner := d.owner[b.index]
	if owner <= 0 || d.nodes[owner].Kind != "class_declaration" || d.nodes[owner].Parent != 0 || !d.static(b) {
		return false
	}
	name := d.declarationName(b.index)
	if name <= 0 || d.nodes[name].Start < d.nodes[b.index].Start || !has(d.text[d.nodes[b.index].Start:d.nodes[name].Start], "private") {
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
		j := d.callName(site.index)
		if j <= 0 || d.raw(j) != b.name || d.target(site.index) != b.name {
			return false
		}
		proven[j] = true
	}
	for i, n := range d.nodes {
		if i == 0 || d.first[i] != 0 {
			continue
		}
		raw := d.raw(i)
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

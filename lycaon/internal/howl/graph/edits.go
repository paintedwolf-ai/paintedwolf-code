package graph

import (
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/howl/relation"
)

func identifier(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for i, r := range s {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

func (q *selection) edit(d *document, index int, original, next, evidence string) bool {
	if len(q.hunks) >= 4096 || index <= 0 || d.generated() || d.raw(index) != original || original == next || !identifier(next) {
		return false
	}
	n := d.nodes[index]
	q.hunks = append(q.hunks, relation.Hunk{Path: d.file.Path, EvidenceID: evidence, Original: original, Replacement: next, Digest: d.file.Digest, Start: n.Start, End: n.End})
	return true
}

func (q *selection) rename(a *analysis, req relation.Rename) bool {
	b, ok := q.defs[req.DefinitionID]
	if !ok || !identifier(req.NewName) || !identifier(b.name) || req.NewName == b.name {
		return false
	}
	kind, _, _ := b.doc.provider.edit("rename")
	if !b.doc.preserveName(b.name, req.NewName) {
		return false
	}
	if kind == label {
		return q.renameLabel(b, req.NewName)
	}
	if b.kind != "function" || kind != callable {
		return false
	}
	if len(b.doc.symbols[symbol{b.doc.owner[b.index], b.name}]) != 1 {
		return false
	}
	spans := map[location]string{}
	name := b.doc.declarationName(b.index)
	if name <= 0 || b.doc.raw(name) != b.name {
		return false
	}
	spans[location{b.doc.file.Path, name}] = b.id()
	for site, target := range q.calls {
		if target.id() != b.id() {
			continue
		}
		source := q.nodes[site]
		d := source.doc
		j := d.callName(source.index)
		if j < 0 {
			return false
		}
		if d.raw(j) != b.name {
			if d.file.Lang != "python" {
				return false
			}
			imp, ok := d.imports[symbol{0, d.name(j)}]
			if !ok || imp.name != b.name || len(imp.origins) != 1 || imp.origins[0].doc != b.doc {
				return false
			}
			continue
		}
		spans[location{d.file.Path, j}] = site
	}
	for _, d := range a.docs {
		for i := range d.nodes {
			if i == 0 || d.first[i] != 0 {
				continue
			}
			text := d.raw(i)
			if text == req.NewName || d.provider.direct() && (strings.EqualFold(text, req.NewName) || text != b.name && strings.EqualFold(text, b.name)) {
				return false
			}
			if text != b.name {
				continue
			}
			key := location{d.file.Path, i}
			evidence, ok := spans[key]
			if !ok {
				if d.file.Lang != "python" || !d.importsDefinition(i, b) {
					return false
				}
				evidence = d.ids[i]
			}
			if !q.edit(d, i, b.name, req.NewName, evidence) {
				return false
			}
			delete(spans, key)

		}
	}
	return len(spans) == 0
}

func (d *document) importsDefinition(i int, target binding) bool {
	parent := d.nodes[i].Parent
	if parent < 0 || d.nodes[parent].Kind != "dotted_name" {
		return false
	}
	top := d.nodes[parent].Parent
	if top < 0 {
		return false
	}
	alias := d.name(i)
	if d.nodes[top].Kind == "aliased_import" {
		alias = d.name(d.field(top, "alias"))
		top = d.nodes[top].Parent
	}
	if top < 0 || d.nodes[top].Kind != "import_from_statement" || d.field(top, "module_name") == parent {
		return false
	}
	imp, ok := d.imports[symbol{d.owner[i], alias}]
	return ok && imp.name == target.name && len(imp.origins) == 1 && imp.origins[0].doc == target.doc
}

func (q *selection) retarget(req relation.Retarget) bool {
	old, ok := q.calls[req.SiteID]
	if !ok || old.id() != req.ExpectedCalleeID || req.ExpectedCalleeID == req.ReplacementID {
		return false
	}
	next, ok := q.defs[req.ReplacementID]
	site := q.nodes[req.SiteID]
	d := site.doc
	kind, _, _ := d.provider.edit("retarget")
	if !ok || next.doc != d || old.doc != d || next.kind != "function" || old.kind != "function" || d.owner[next.index] != d.owner[old.index] || kind != callable {
		return false
	}
	field := d.callName(site.index)
	if field <= 0 || d.raw(field) != old.name || !d.sameSignature(old.index, next.index) {
		return false
	}
	if len(d.args(site.index)) != len(d.parameters[old.index]) {
		return false
	}
	if _, duplicate := q.replace[site.location()]; duplicate {
		return false
	}
	q.replace[site.location()] = next.location()
	return q.edit(d, field, old.name, next.name, req.SiteID)
}

// Require identical declaration headers apart from the name, preserving
// receiver, modifiers, labels, parameter types and declared results.
func (d *document) sameSignature(left, right int) bool {
	if d.nodes[left].Kind != d.nodes[right].Kind {
		return false
	}
	header := func(i int) (string, bool) {
		name, body := d.declarationName(i), d.functionBody(i)
		if name <= 0 || body <= 0 || d.nodes[name].Start < d.nodes[i].Start || d.nodes[name].End > d.nodes[body].Start {
			return "", false
		}
		return strings.TrimSpace(d.text[d.nodes[i].Start:d.nodes[name].Start] + "#" + d.text[d.nodes[name].End:d.nodes[body].Start]), true
	}
	before, ok := header(left)
	after, valid := header(right)
	return ok && valid && before == after
}

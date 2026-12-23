package graph

import (
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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
	if len(q.hunks) >= 4096 || index <= 0 || d.unit.generated || d.unit.raw(index) != original || original == next || !identifier(next) {
		return false
	}
	n := d.unit.nodes[index]
	q.hunks = append(q.hunks, relation.Hunk{Path: d.unit.file.Path, EvidenceID: evidence, Original: original, Replacement: next, Digest: d.unit.file.Digest, Start: n.Start, End: n.End})
	return true
}

func (q *selection) rename(a *analysis, req relation.Rename) bool {
	b, ok := q.defs[req.DefinitionID]
	if !ok || !identifier(req.NewName) || !identifier(b.name) || req.NewName == b.name {
		return false
	}
	kind, _, _ := b.doc.provider.edit("rename")
	declKind := ""
	if b.index >= 0 && b.index < len(b.doc.unit.nodes) {
		declKind = b.doc.unit.nodes[b.index].Kind
	}
	if !b.doc.preserveName(declKind, b.name, req.NewName) {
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
	name := b.doc.unit.declarationName(b.index)
	if name <= 0 || b.doc.unit.raw(name) != b.name {
		return false
	}
	spans[location{b.doc.unit.file.Path, name}] = b.id()
	for site, target := range q.calls {
		if target.id() != b.id() {
			continue
		}
		source := q.nodes[site]
		d := source.doc
		j := d.unit.callName(source.index)
		if j < 0 {
			return false
		}
		if d.unit.raw(j) != b.name {
			if !importedAlias(d, source.index, d.unit.name(j), b) {
				return false
			}
			continue
		}
		spans[location{d.unit.file.Path, j}] = site
	}
	for _, d := range a.docs {
		for i := range d.unit.nodes {
			if i == 0 || d.unit.first[i] != 0 {
				continue
			}
			text := d.unit.raw(i)
			caseInsensitive := d.provider.names == nameCaseInsensitive
			if text == req.NewName || caseInsensitive && (strings.EqualFold(text, req.NewName) || text != b.name && strings.EqualFold(text, b.name)) {
				return false
			}
			if text != b.name {
				if d.unit.file.Lang == "elixir" && strings.TrimSpace(text) == b.name+":" && d.importsDefinition(i, b) {
					n := d.unit.nodes[i]
					if len(q.hunks) >= 4096 || d.unit.generated || n.Start+len(b.name) > n.End {
						return false
					}
					q.hunks = append(q.hunks, relation.Hunk{Path: d.unit.file.Path, EvidenceID: d.ids[i], Original: b.name, Replacement: req.NewName, Digest: d.unit.file.Digest, Start: n.Start, End: n.Start + len(b.name)})
				}
				continue
			}
			key := location{d.unit.file.Path, i}
			evidence, ok := spans[key]
			if !ok {
				if !d.importsDefinition(i, b) && (d != b.doc || !exportsDefinition(d, i, b)) {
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

func importedAlias(d *document, site int, alias string, target binding) bool {
	for owner := d.owner[site]; ; owner = d.owner[owner] {
		if imp, ok := d.imports[symbol{owner, alias}]; ok {
			return imp.name == target.name && len(imp.origins) == 1 && imp.origins[0].file == target.doc.unit.file.Path
		}
		if owner == 0 {
			return false
		}
	}
}

func (d *document) importsDefinition(i int, target binding) bool {
	for _, imp := range d.imports {
		if imp.nameNode == i && imp.name == target.name && len(imp.origins) == 1 && imp.origins[0].file == target.doc.unit.file.Path {
			return true
		}
	}
	if d.unit.file.Lang != "python" {
		return false
	}
	parent := d.unit.nodes[i].Parent
	if parent < 0 || d.unit.nodes[parent].Kind != "dotted_name" {
		return false
	}
	top := d.unit.nodes[parent].Parent
	if top < 0 {
		return false
	}
	alias := d.unit.name(i)
	if d.unit.nodes[top].Kind == "aliased_import" {
		alias = d.unit.name(d.unit.field(top, "alias"))
		top = d.unit.nodes[top].Parent
	}
	if top < 0 || d.unit.nodes[top].Kind != "import_from_statement" || d.unit.field(top, "module_name") == parent {
		return false
	}
	imp, ok := d.imports[symbol{d.owner[i], alias}]
	return ok && imp.name == target.name && len(imp.origins) == 1 && imp.origins[0].file == target.doc.unit.file.Path
}

func exportsDefinition(d *document, i int, target binding) bool {
	switch d.unit.file.Lang {
	case "scheme":
		p := d.unit.nodes[i].Parent
		if p <= 0 || d.unit.nodes[p].Kind != "list" || d.unit.first[p] == 0 || d.unit.raw(d.unit.first[p]) != "export" {
			return false
		}
		lib := d.unit.nodes[p].Parent
		return lib > 0 && d.unit.first[lib] != 0 && d.unit.raw(d.unit.first[lib]) == "define-library" && d.unit.name(i) == target.name
	case "commonlisp":
		p := d.unit.nodes[i].Parent
		if p <= 0 || d.unit.nodes[p].Kind != "kwd_lit" {
			return false
		}
		opt := d.unit.nodes[p].Parent
		if opt <= 0 || d.unit.nodes[opt].Kind != "list_lit" || d.unit.first[opt] == 0 {
			return false
		}
		head, _ := lispDesignator(d.unit, d.unit.first[opt])
		def := d.unit.nodes[opt].Parent
		return head == "export" && def > 0 && d.unit.first[def] != 0 && strings.ToLower(d.unit.raw(d.unit.first[def])) == "defpackage" && strings.EqualFold(d.unit.name(i), target.name)
	}
	return false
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
	field := d.unit.callName(site.index)
	if field <= 0 || d.unit.raw(field) != old.name || !d.sameSignature(old.index, next.index) {
		return false
	}
	if len(d.unit.args(site.index)) != len(d.parameters[old.index]) {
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
	if d.unit.nodes[left].Kind != d.unit.nodes[right].Kind {
		return false
	}
	header := func(i int) (string, bool) {
		name, body := d.unit.declarationName(i), d.unit.functionBody(i)
		if name <= 0 || body <= 0 || d.unit.nodes[name].Start < d.unit.nodes[i].Start || d.unit.nodes[name].End > d.unit.nodes[body].Start {
			return "", false
		}
		return strings.TrimSpace(d.unit.text[d.unit.nodes[i].Start:d.unit.nodes[name].Start] + "#" + d.unit.text[d.unit.nodes[name].End:d.unit.nodes[body].Start]), true
	}
	before, ok := header(left)
	after, valid := header(right)
	return ok && valid && before == after
}

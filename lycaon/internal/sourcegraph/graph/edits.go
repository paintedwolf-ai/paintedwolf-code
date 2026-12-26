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

func (q *selection) edit(d *document, at place, original, next, evidence string) bool {
	if at.node == 0 || d.unit.generated() || d.unit.text[at.start:at.end] != original || original == next || !identifier(next) {
		return false
	}
	q.hunks = append(q.hunks, relation.Hunk{Path: d.unit.file.Path, EvidenceID: evidence, Original: original, Replacement: next, Digest: d.unit.file.Digest, Start: at.start, End: at.end})
	return true
}

// renameAll returns the targets that cannot be renamed. Each is judged against
// the source as it is, so two targets of one request may not take one name.
func (q *selection) renameAll(a *analysis, requests []relation.Rename) []string {
	conflicts := make([]bool, len(requests))
	for i := range requests {
		bi, okI := q.defs[requests[i].DefinitionID]
		for j := i + 1; j < len(requests); j++ {
			bj, okJ := q.defs[requests[j].DefinitionID]
			same := requests[i].NewName == requests[j].NewName
			if !same && okI && bi.doc != nil && bi.doc.provider.sameName(requests[i].NewName, requests[j].NewName) {
				same = true
			}
			if !same && okJ && bj.doc != nil && bj.doc.provider.sameName(requests[i].NewName, requests[j].NewName) {
				same = true
			}
			if same {
				conflicts[i], conflicts[j] = true, true
			}
		}
	}
	var unsafe []string
	for i, request := range requests {
		if conflicts[i] || !q.rename(a, request) {
			unsafe = append(unsafe, request.DefinitionID)
		}
	}
	return unsafe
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
	if b.at.node == 0 {
		return false
	}
	spans[location{b.doc.unit.file.Path, b.at.node}] = b.id()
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
			if d.unit.file.Lang != "python" {
				return false
			}
			imp, ok := d.imports[symbol{0, d.unit.name(j)}]
			if !ok || imp.name != b.name || len(imp.origins) != 1 || imp.origins[0].doc != b.doc {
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
			if d.provider.sameName(text, req.NewName) || text != b.name && d.provider.sameName(text, b.name) {
				return false
			}
			if text != b.name {
				continue
			}
			key := location{d.unit.file.Path, i}
			evidence, ok := spans[key]
			if !ok {
				if d.unit.file.Lang != "python" || !d.importsDefinition(i, b) {
					return false
				}
				evidence = d.ids[i]
			}
			if !q.edit(d, d.unit.whole(i), b.name, req.NewName, evidence) {
				return false
			}
			delete(spans, key)

		}
	}
	return len(spans) == 0
}

func (d *document) importsDefinition(i int, target binding) bool {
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
	return q.edit(d, d.unit.whole(field), old.name, next.name, req.SiteID)
}

// Require identical declaration headers apart from the name, preserving
// receiver, modifiers, labels, parameter types and declared results.
func (d *document) sameSignature(left, right int) bool {
	if d.unit.nodes[left].Kind != d.unit.nodes[right].Kind {
		return false
	}
	header := func(i int) (string, bool) {
		name, body := d.definitions[i].at, d.unit.functionBody(i)
		if name.node == 0 || body <= 0 || name.start < d.unit.nodes[i].Start || name.end > d.unit.nodes[body].Start {
			return "", false
		}
		return strings.TrimSpace(d.unit.text[d.unit.nodes[i].Start:name.start] + "#" + d.unit.text[name.end:d.unit.nodes[body].Start]), true
	}
	before, ok := header(left)
	after, valid := header(right)
	return ok && valid && before == after
}

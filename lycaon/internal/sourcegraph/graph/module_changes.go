package graph

import "strings"

// Top-level statements, imports and structural documents can change without
// changing any nested symbol. Compare the uncovered source intervals rather
// than attributing the same changed declaration to the module a second time.
func (d *document) outsideDeclarations() string {
	offset := 0
	var text strings.Builder
	for i, n := range d.unit.nodes {
		if i == 0 || n.Start < offset {
			continue
		}
		if _, bound := d.definitions[i]; !bound {
			continue
		}
		text.WriteString(d.unit.text[offset:n.Start])
		offset = n.End
	}
	text.WriteString(d.unit.text[offset:])
	return strings.TrimSpace(text.String())
}
func moduleChanges(out rows, old, current *analysis, complete bool) {
	prior := map[string]*document{}
	for _, d := range old.docs {
		prior[d.unit.file.Path] = d
	}
	for _, d := range current.docs {
		b := prior[d.unit.file.Path]
		delete(prior, d.unit.file.Path)
		if b == nil {
			if d.outsideDeclarations() != "" {
				if complete {
					change(out, binding{}, d.definitions[0], "added", "unmatched")
				} else {
					change(out, binding{}, d.definitions[0], "uncertain", "missing")
				}
			}
			continue
		}
		if b.unit.file.Digest == d.unit.file.Digest || b.outsideDeclarations() == d.outsideDeclarations() {
			continue
		}
		if b.unit.malformed || d.unit.malformed || b.unit.file.Lang != d.unit.file.Lang {
			change(out, b.definitions[0], d.definitions[0], "uncertain", "different_construct")
			continue
		}
		out.add("definition_pairs", b.ids[0], d.ids[0], "matched")
		change(out, b.definitions[0], d.definitions[0], "modified", "matched")
	}
	for _, d := range old.docs {
		if prior[d.unit.file.Path] == nil || d.outsideDeclarations() == "" {
			continue
		}
		if complete {
			change(out, d.definitions[0], binding{}, "removed", "unmatched")
		} else {
			change(out, d.definitions[0], binding{}, "uncertain", "missing")
		}
	}
}

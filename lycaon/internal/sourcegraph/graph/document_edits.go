package graph

import "strings"

// labelReader reads the names that documents and settings give to their parts,
// such as an anchor, a stage or a namespace.
type labelReader struct{ unit *unit }

// declared returns the kind and name of a label that node i declares.
func (r labelReader) declared(i int) (string, string) {
	n := r.unit.nodes[i]
	switch r.unit.file.Lang {
	case "xml":
		if n.Kind == "AttValue" && r.unit.nodes[n.Parent].Kind == "Attribute" {
			if prefix, ok := strings.CutPrefix(r.unit.raw(r.unit.first[n.Parent]), "xmlns:"); ok {
				return "namespace", prefix
			}
		}
	case "yaml":
		if n.Kind == "anchor_name" {
			return "anchor", r.unit.name(i)
		}
	case "dockerfile":
		if n.Kind == "image_alias" {
			return "stage", r.unit.name(i)
		}
	case "html":
		if has("quoted_attribute_value attribute_value", n.Kind) && r.unit.nodes[n.Parent].Kind == "attribute" && strings.EqualFold(r.unit.raw(r.unit.first[n.Parent]), "id") {
			return "control", r.unit.name(i)
		}
	case "hcl":
		if n.Kind == "identifier" && r.unit.nodes[n.Parent].Kind == "attribute" && r.unit.first[n.Parent] == i {
			block := r.unit.ancestor(i, "block")
			if block > 0 && r.unit.raw(r.unit.first[block]) == "locals" && r.unit.ancestor(block, "block") < 0 {
				return "local", r.unit.name(i)
			}
		}
	}
	return "", ""
}

// place leaves out the quotes and prefixes around a declared label.
func (r labelReader) place(i int, name string) place {
	n, lead := r.unit.nodes[i], ""
	switch {
	case r.unit.file.Lang == "xml" && n.Kind == "AttValue":
		i, lead = r.unit.first[n.Parent], "xmlns:"
	case r.unit.file.Lang == "proto" && n.Kind == "message":
		if n.Parent != 0 {
			return place{}
		}
		i = r.unit.first[i]
	case n.Kind == "pair":
		i = r.unit.field(i, "key")
	}
	return r.unit.spelled(i, name, lead)
}

// use finds a label's name in a reference, which may qualify it.
func (r labelReader) use(i int, name string) place {
	raw, at := r.unit.raw(i), r.unit.whole(i)
	switch {
	case r.unit.file.Lang == "xml" && strings.HasPrefix(raw, name+":"):
		at.end = at.start + len(name)
		return at
	case r.unit.file.Lang == "proto" && strings.HasSuffix(raw, "."+name):
		at.start = at.end - len(name)
		return at
	}
	return r.unit.spelled(i, name, "--from=")
}

func (q *selection) renameLabel(b binding, name string) bool {
	if !has("control stage local anchor field namespace type", b.kind) {
		return false
	}
	d := b.doc
	if b.kind == "type" && d.unit.file.Lang != "proto" || b.kind == "field" && d.unit.file.Lang != "json" {
		return false
	}
	for _, other := range q.defs {
		if other.kind != b.kind || other.location() == b.location() {
			continue
		}
		if other.doc != d && b.kind != "local" && b.kind != "type" {
			continue
		}
		if strings.EqualFold(other.name, name) || strings.EqualFold(other.name, b.name) {
			return false
		}
	}
	if !q.edit(d, b.at, b.name, name, b.id()) {
		return false
	}
	for id, target := range q.refs {
		if target.id() != b.id() {
			continue
		}
		use := q.nodes[id]
		if !q.edit(use.doc, labelReader{use.doc.unit}.use(use.index, b.name), b.name, name, use.id()) {
			return false
		}
	}
	return true
}

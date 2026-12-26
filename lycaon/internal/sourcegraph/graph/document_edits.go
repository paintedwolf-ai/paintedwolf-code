package graph

import "strings"

func (d *document) documentName(i int) (string, string) {
	n := d.unit.nodes[i]
	switch d.unit.file.Lang {
	case "xml":
		if n.Kind == "AttValue" && d.unit.nodes[n.Parent].Kind == "Attribute" {
			if prefix, ok := strings.CutPrefix(d.unit.raw(d.unit.first[n.Parent]), "xmlns:"); ok {
				return "namespace", prefix
			}
		}
	case "yaml":
		if n.Kind == "anchor_name" {
			return "anchor", d.unit.name(i)
		}
	case "dockerfile":
		if n.Kind == "image_alias" {
			return "stage", d.unit.name(i)
		}
	case "html":
		if has("quoted_attribute_value attribute_value", n.Kind) && d.unit.nodes[n.Parent].Kind == "attribute" && strings.EqualFold(d.unit.raw(d.unit.first[n.Parent]), "id") {
			return "control", d.unit.name(i)
		}
	case "hcl":
		if n.Kind == "identifier" && d.unit.nodes[n.Parent].Kind == "attribute" && d.unit.first[n.Parent] == i {
			block := d.unit.ancestor(i, "block")
			if block > 0 && d.unit.raw(d.unit.first[block]) == "locals" && d.unit.ancestor(block, "block") < 0 {
				return "local", d.unit.name(i)
			}
		}
	}
	return "", ""
}

// labelPlace leaves out the quotes and prefixes around a declared label.
func (d *document) labelPlace(i int, name string) place {
	n, lead := d.unit.nodes[i], ""
	switch {
	case d.unit.file.Lang == "xml" && n.Kind == "AttValue":
		i, lead = d.unit.first[n.Parent], "xmlns:"
	case d.unit.file.Lang == "proto" && n.Kind == "message":
		if n.Parent != 0 {
			return place{}
		}
		i = d.unit.first[i]
	case n.Kind == "pair":
		i = d.unit.field(i, "key")
	}
	return d.unit.spelled(i, name, lead)
}

// usePlace finds a label's name in a reference, which may qualify it.
func (d *document) usePlace(i int, name string) place {
	raw, at := d.unit.raw(i), d.unit.whole(i)
	switch {
	case d.unit.file.Lang == "xml" && strings.HasPrefix(raw, name+":"):
		at.end = at.start + len(name)
		return at
	case d.unit.file.Lang == "proto" && strings.HasSuffix(raw, "."+name):
		at.start = at.end - len(name)
		return at
	}
	return d.unit.spelled(i, name, "--from=")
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
		if d.provider.sameName(other.name, name) || d.provider.sameName(other.name, b.name) {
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
		if !q.edit(use.doc, use.doc.usePlace(use.index, b.name), b.name, name, use.id()) {
			return false
		}
	}
	return true
}

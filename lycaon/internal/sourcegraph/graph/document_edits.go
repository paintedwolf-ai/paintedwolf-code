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

// Resolve the syntax bearing a selected label. Keep delimiters and attribute
// quoting intact by editing only the original identifier bytes.
func (q *selection) editLabel(b binding, old, name string) bool {
	d := b.doc
	i := b.index
	if d.unit.file.Lang == "xml" && d.unit.nodes[i].Kind == "AttValue" {
		i = d.unit.first[d.unit.nodes[i].Parent]
	}
	if d.unit.file.Lang == "proto" && d.unit.nodes[i].Kind == "message" {
		if d.unit.nodes[i].Parent != 0 {
			return false
		}
		i = d.unit.first[i]
	}
	if d.unit.nodes[i].Kind == "pair" {
		i = d.unit.field(i, "key")
	}
	if i <= 0 {
		return false
	}
	raw := d.unit.raw(i)
	if raw == old {
		return q.edit(d, i, old, name, b.id())
	}
	var offset int
	switch {
	case d.unit.file.Lang == "xml" && raw == "xmlns:"+old:
		offset = len("xmlns:")
	case d.unit.file.Lang == "xml" && strings.HasPrefix(raw, old+":"):
		offset = 0
	case d.unit.file.Lang == "proto" && strings.HasSuffix(raw, "."+old):
		offset = len(raw) - len(old)
	case raw == "--from="+old:
		offset = len("--from=")
	case raw == "\""+old+"\"" || raw == "'"+old+"'":
		offset = 1
	default:
		return false
	}
	if !q.edit(d, i, raw, name, b.id()) {
		return false
	}
	h := &q.hunks[len(q.hunks)-1]
	h.Start += offset
	h.End = h.Start + len(old)
	h.Original = old
	return true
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
	if !q.editLabel(b, b.name, name) {
		return false
	}
	for id, target := range q.refs {
		if target.id() != b.id() {
			continue
		}
		if !q.editLabel(q.nodes[id], b.name, name) {
			return false
		}
	}
	return true
}

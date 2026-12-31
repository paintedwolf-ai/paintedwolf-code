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

func (u *unit) declarationName(i int) int {
	switch u.file.Lang {
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" && u.first[i] > 0 {
			return u.field(u.first[i], "pattern")
		}

	case "commonlisp", "scheme":
		return u.first[i]
	case "clojure":
		return u.word(u.next[u.first[i]])
	case "julia":
		if u.nodes[i].Kind == "assignment" {
			return u.first[u.first[i]]
		}
	case "elixir":
		if args := u.next[u.first[i]]; args > 0 && u.first[args] > 0 {
			return u.first[u.first[args]]
		}
	}
	name := u.field(i, "name", "declarator", "function", "lhs", "pattern")
	if name < 0 && has("kotlin powershell", u.file.Lang) {
		name = u.first[i]
	}
	if name > 0 && u.nodes[name].Kind == "function_declarator" {
		return u.field(name, "declarator")
	}
	if name < 0 && u.file.Lang == "cairo" {
		return u.firstName(i)
	}
	return u.word(name)
}

func (d descriptor) definesLabels() bool {
	return d.scope == structural && has("anchor stage label_control local_traversal json_pointer namespace imported_message", d.construct)
}

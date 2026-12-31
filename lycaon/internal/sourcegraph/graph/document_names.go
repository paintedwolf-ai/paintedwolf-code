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

func (u *unit) declarationName(i int) int {
	switch u.file.Lang {
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" && u.first[i] > 0 {
			return u.field(u.first[i], "pattern")
		}

	case "cairo":
		i = u.cairoSignature(i)
	case "commonlisp":
		if header := u.first[i]; header > 0 && u.nodes[header].Kind == "defun_header" {
			return u.first[header]
		}
		return u.first[i]
	case "scheme":
		if head := u.first[i]; head > 0 && has("define define-syntax", u.raw(head)) {
			name := u.next[head]
			if name > 0 && u.nodes[name].Kind == "list" {
				return u.first[name]
			}
			return name
		}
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

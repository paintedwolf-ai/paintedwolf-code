package graph

import "strings"

// webRequire is the module that a require call with a literal argument loads,
// and the member taken from it at once, if any.
func webRequire(u *unit, i int) (module, member string) {
	if i < 0 {
		return "", ""
	}
	if u.nodes[i].Kind == "member_expression" {
		module, inner := webRequire(u, u.field(i, "object"))
		if module == "" || inner != "" {
			return "", ""
		}
		return module, u.name(u.field(i, "property"))
	}
	if u.nodes[i].Kind != "call_expression" || u.raw(u.first[i]) != "require" {
		return "", ""
	}
	return webLiteralArgument(u, i), ""
}

func webLiteralArgument(u *unit, call int) string {
	list := u.field(call, "arguments")
	if list < 0 {
		return ""
	}
	args := u.children(list)
	if len(args) != 1 || u.nodes[args[0]].Kind != "string" {
		return ""
	}
	return u.name(args[0])
}

// webLoad reports the module that a call of require or import loads. A
// declaration that names what it takes from a module binds those names.
func webLoad(d *document, i int) {
	u := d.unit
	if u.nodes[i].Kind == "call_expression" {
		if !has("require import", u.raw(u.first[i])) {
			return
		}
		module := webLiteralArgument(u, i)
		at := u.nodes[i].Parent
		if at > 0 && u.nodes[at].Kind == "member_expression" {
			at = u.nodes[at].Parent
		}
		if module != "" && (at < 0 || !webRequires(u, at)) {
			importRow(d, i, module, "", "")
		}
		return
	}
	if !webRequires(u, i) {
		return
	}
	module, member := webRequire(u, u.field(i, "value"))
	name := u.field(i, "name")
	if u.nodes[name].Kind == "identifier" {
		bindNamed(d, i, -1, module, member, u.name(name))
		return
	}
	for c := u.first[name]; c != 0; c = u.next[c] {
		switch u.nodes[c].Kind {
		case "shorthand_property_identifier_pattern":
			bindNamed(d, c, c, module, u.name(c), u.name(c))
		case "pair_pattern":
			if to := u.field(c, "value"); to >= 0 && u.nodes[to].Kind == "identifier" {
				key := u.field(c, "key")
				bindNamed(d, c, key, module, u.name(key), u.name(to))
			}
		}
	}
}

// webRequires reports a declaration whose names are imports.
func webRequires(u *unit, i int) bool {
	if !has(webLanguages, u.file.Lang) || u.nodes[i].Kind != "variable_declarator" {
		return false
	}
	module, member := webRequire(u, u.field(i, "value"))
	name := u.field(i, "name")
	return module != "" && name >= 0 && (u.nodes[name].Kind == "identifier" || member == "" && u.nodes[name].Kind == "object_pattern")
}

// commonExport is the name under which an assignment at the top of a file
// exports its value. The value of module.exports itself is what an import of
// the default gets.
func commonExport(u *unit, i int) string {
	if u.nodes[i].Kind != "assignment_expression" || u.nodes[u.nodes[i].Parent].Kind != "expression_statement" || u.nodes[u.nodes[i].Parent].Parent != 0 {
		return ""
	}
	target := u.raw(u.field(i, "left"))
	if target == "module.exports" {
		return webDefault
	}
	name, ok := strings.CutPrefix(strings.TrimPrefix(target, "module."), "exports.")
	if !ok || strings.ContainsAny(name, ".[(") {
		return ""
	}
	return name
}

// commonObject reports the object literal whose members a file exports.
func commonObject(u *unit, i int) bool {
	return i > 0 && u.nodes[i].Kind == "object" && u.nodes[i].Field == "right" && commonExport(u, u.nodes[i].Parent) == webDefault
}

// commonExports records what an assignment to module.exports or to a member of
// it exports. A function written there is a definition with that name.
func commonExports(d *document, i int) {
	u := d.unit
	name := commonExport(u, i)
	if name == "" {
		return
	}
	value := u.field(i, "right")
	commonForward(d, i, name, value)
	if name != webDefault || value < 0 {
		return
	}
	if module, member := webRequire(u, value); module != "" && member == "" {
		d.links.stars = append(d.links.stars, module)
	}
	if !commonObject(u, value) {
		return
	}
	for c := u.first[value]; c != 0; c = u.next[c] {
		switch u.nodes[c].Kind {
		case "shorthand_property_identifier":
			d.links.forward(d.owner[c], u.name(c), imported{node: c, nameNode: -1, name: u.name(c)})
		case "pair":
			if key := u.field(c, "key"); u.nodes[key].Kind != "computed_property_name" {
				commonForward(d, c, u.name(key), u.field(c, "value"))
			}
		case "spread_element":
			if module, member := webRequire(u, u.first[c]); module != "" && member == "" {
				d.links.stars = append(d.links.stars, module)
			}
		}
	}
}

func commonForward(d *document, i int, alias string, value int) {
	if value < 0 {
		return
	}
	to := imported{node: i, nameNode: -1}
	if module, member := webRequire(d.unit, value); module != "" {
		if to.module, to.name = module, member; member == "" {
			to.name = webDefault
		}
	} else if d.unit.nodes[value].Kind == "identifier" {
		to.name = d.unit.name(value)
	} else {
		return
	}
	d.links.forward(d.owner[i], alias, to)
}

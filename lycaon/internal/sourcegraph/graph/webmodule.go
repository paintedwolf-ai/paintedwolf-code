package graph

import (
	"slices"
	"strings"
)

// webLanguages share one module system. A Vue file's scripts import from it.
const webLanguages = "javascript typescript tsx vue"

// webDefault is the name that a default export has in its module.
const webDefault = "default"

func webImport(d *document, i int) {
	u := d.unit
	if source := u.field(i, "source"); source >= 0 {
		webNames(d, i, u.name(source))
		return
	}
	if u.nodes[i].Kind == "export_statement" {
		webExport(d, i)
		return
	}
	// import name = require("module")
	for c := u.first[i]; c != 0; c = u.next[c] {
		if source := u.field(c, "source"); source >= 0 {
			bindNamed(d, c, -1, u.name(source), "", u.name(u.firstName(c)))
		}
	}
}

// webNames binds what an import or a re-export takes from a module.
func webNames(d *document, i int, module string) {
	u := d.unit
	text := strings.TrimSpace(u.raw(i))
	typeOnly := strings.HasPrefix(text, "export type ") || strings.HasPrefix(text, "import type ")
	named := false
	for j := i + 1; j < len(u.nodes) && u.nodes[j].Start < u.nodes[i].End; j++ {
		var symbol, alias string
		nameNode := -1
		switch u.nodes[j].Kind {
		case "import_specifier", "export_specifier":
			symbol, alias = importName(d, j)
			nameNode = lastNamedLeaf(u, j, symbol)
		case "namespace_import", "namespace_export":
			// The module itself is bound; a member call resolves through
			// the module's own exports.
			alias = u.name(u.firstName(j))
		case "identifier":
			if u.nodes[u.nodes[j].Parent].Kind != "import_clause" {
				continue
			}
			symbol, alias = webDefault, u.name(j)
		case "export_clause", "named_imports":
			named = true
			continue
		default:
			continue
		}
		named = true
		if typeOnly || strings.HasPrefix(u.raw(j), "type ") {
			importRow(d, j, module, symbol, alias)
			d.links.mask(d.scope[j], j, alias)
			continue
		}
		bindNamed(d, j, nameNode, module, symbol, alias)
	}
	if named {
		return
	}
	importRow(d, i, module, "", "")
	if u.nodes[i].Kind == "export_statement" {
		d.links.stars = append(d.links.stars, module)
	}
}

// webExport records the names under which a statement exports declarations of
// its own file. An export of the declaration it contains needs no record.
func webExport(d *document, i int) {
	u := d.unit
	if clause := u.first[i]; clause > 0 && u.nodes[clause].Kind == "export_clause" {
		for j := u.first[clause]; j != 0; j = u.next[j] {
			if u.nodes[j].Kind == "export_specifier" {
				name, alias := importName(d, j)
				d.links.forward(d.owner[j], alias, imported{node: j, nameNode: -1, name: name})
			}
		}
		return
	}
	if !exportsDefault(u, i) {
		return
	}
	name := ""
	if j := u.field(i, "value"); j >= 0 && u.nodes[j].Kind == "identifier" {
		name = u.name(j)
	} else if j := u.field(i, "declaration"); j >= 0 {
		name = u.name(u.field(j, "name"))
	}
	if name != "" {
		d.links.forward(d.owner[i], webDefault, imported{node: i, nameNode: -1, name: name})
	}
}

func exportsDefault(u *unit, i int) bool {
	return strings.HasPrefix(u.raw(i), "export default")
}

// finalizeWebExports follows exported names to the imports they were taken
// from, and drops those whose function is replaced by an assignment.
func finalizeWebExports(d *document) {
	replaced := func(k symbol) bool {
		return slices.ContainsFunc(d.links.masks[k], func(m int) bool { return constFunction(d.unit, m) < 0 })
	}
	for k, to := range d.links.reexports {
		if to.module != "" || to.invalid {
			continue
		}
		local := symbol{k.scope, to.name}
		if imp, ok := d.links.imports[local]; ok {
			to.module, to.name, to.invalid = imp.module, imp.name, imp.invalid
			d.links.reexports[k] = to
		} else if replaced(local) {
			delete(d.links.reexports, k)
		}
	}
	for i, dec := range d.decls {
		if i != 0 && dec.exported && dec.kind == "function" && replaced(symbol{d.owner[i], dec.name}) {
			dec.exported = false
			d.decls[i] = dec
		}
	}
}

// webNaming is the node that names the function value i: the declarator of a
// const, or what exports it, which is a statement, an assignment to
// module.exports or a member of the object assigned to it. It is -1 for every
// other function.
func webNaming(u *unit, i int) int {
	if !has(webLanguages, u.file.Lang) || !has("arrow_function function_expression", u.nodes[i].Kind) || !has("value right", u.nodes[i].Field) {
		return -1
	}
	p := u.nodes[i].Parent
	switch u.nodes[p].Kind {
	case "assignment_expression":
		if commonExport(u, p) != "" {
			return p
		}
	case "pair":
		if commonObject(u, u.nodes[p].Parent) && u.nodes[u.field(p, "key")].Kind != "computed_property_name" {
			return p
		}
	case "export_statement":
		return p
	case "variable_declarator":
		name, statement := u.field(p, "name"), u.nodes[p].Parent
		if name >= 0 && u.nodes[name].Kind == "identifier" && u.nodes[statement].Kind == "lexical_declaration" && strings.HasPrefix(u.raw(statement), "const") {
			return p
		}
	}
	return -1
}

// constFunction is the function held by the const that name declares, or -1.
func constFunction(u *unit, name int) int {
	p := u.nodes[name].Parent
	if p < 0 || u.nodes[p].Kind != "variable_declarator" || u.nodes[name].Field != "name" {
		return -1
	}
	if fn := u.field(p, "value"); fn >= 0 && webNaming(u, fn) == p {
		return fn
	}
	return -1
}

// webDefinition gives a function value the name it is bound to. The statement
// around it then declares nothing more by that name.
func webDefinition(u *unit, i int, tag Declaration) (Declaration, bool) {
	switch u.nodes[i].Kind {
	case "arrow_function", "function_expression":
		switch p := webNaming(u, i); {
		case p < 0:
		case u.nodes[p].Kind == "export_statement":
			return Declaration{Name: webDefault, Kind: "function"}, true
		case u.nodes[p].Kind == "assignment_expression":
			return Declaration{Name: commonExport(u, p), Kind: "function"}, true
		case u.nodes[p].Kind == "pair":
			return Declaration{Name: u.name(u.field(p, "key")), Kind: "function"}, true
		default:
			return Declaration{Name: u.name(u.field(p, "name")), Kind: "function"}, true
		}
	case "variable_declarator":
		return tag, constFunction(u, u.first[i]) < 0 && !webRequires(u, i)
	case "lexical_declaration":
		for c := u.first[i]; c != 0; c = u.next[c] {
			if name := u.first[c]; name > 0 && u.name(name) == tag.Name && (constFunction(u, name) >= 0 || webRequires(u, c)) {
				return tag, false
			}
		}
	}
	return tag, true
}

func webExported(u *unit, i int) bool {
	p := u.nodes[i].Parent
	if naming := webNaming(u, i); naming >= 0 {
		if p = naming; u.nodes[p].Kind == "variable_declarator" {
			p = u.nodes[u.nodes[p].Parent].Parent
		}
		return has("export_statement assignment_expression pair", u.nodes[p].Kind)
	}
	if u.nodes[i].Kind == "method_definition" && p >= 0 {
		return commonObject(u, p)
	}
	if u.nodes[i].Kind == "variable_declarator" && p >= 0 {
		p = u.nodes[p].Parent
	}
	return p >= 0 && u.nodes[p].Kind == "export_statement" && !exportsDefault(u, p)
}

// webShadowed reports a name that holds another value by the time of site.
func webShadowed(u *unit, masks []int, site int) bool {
	return slices.ContainsFunc(masks, func(m int) bool { return m <= site && constFunction(u, m) < 0 })
}

// webBlocks are the statements that end the scope of a declaration in them.
const webBlocks = "statement_block switch_case switch_default for_statement for_in_statement"

// webVisible reports whether a bare name at site can mean declaration i.
func webVisible(u *unit, i, site int) bool {
	statement := i
	switch u.nodes[i].Kind {
	case "method_definition":
		return false
	case "arrow_function", "function_expression":
		naming := webNaming(u, i)
		if naming < 0 {
			return withinNode(u, site, i)
		}
		if has("assignment_expression pair", u.nodes[naming].Kind) {
			// The name is a member of an object, not a variable.
			return false
		}
		if statement = naming; u.nodes[naming].Kind == "variable_declarator" {
			statement = u.nodes[naming].Parent
		}
	}
	block := u.nodes[statement].Parent
	if block > 0 && u.nodes[block].Kind == "export_statement" {
		block = u.nodes[block].Parent
	}
	return block <= 0 || !has(webBlocks, u.nodes[block].Kind) || withinNode(u, site, block)
}

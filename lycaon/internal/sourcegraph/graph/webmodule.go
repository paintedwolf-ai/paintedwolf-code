package graph

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// webLanguages share one module system. A Vue file's scripts import from it.
const webLanguages = "javascript typescript vue"

// webDefault is the name that a default export has in its module.
const webDefault = "default"

func (d *document) webImport(i int) {
	u := d.unit
	if source := u.field(i, "source"); source >= 0 {
		d.webNames(i, u.name(source))
		return
	}
	if u.nodes[i].Kind == "export_statement" {
		d.webExport(i)
		return
	}
	// import name = require("module")
	for c := u.first[i]; c != 0; c = u.next[c] {
		if source := u.field(c, "source"); source >= 0 {
			d.bind(c, u.name(source), "", u.name(u.firstName(c)))
		}
	}
}

// webNames binds what an import or a re-export takes from a module.
func (d *document) webNames(i int, module string) {
	u := d.unit
	text := strings.TrimSpace(u.raw(i))
	typeOnly := strings.HasPrefix(text, "export type ") || strings.HasPrefix(text, "import type ")
	named := false
	for j := i + 1; j < len(u.nodes) && u.nodes[j].Start < u.nodes[i].End; j++ {
		var symbol, alias string
		nameNode := -1
		switch u.nodes[j].Kind {
		case "import_specifier", "export_specifier":
			symbol, alias = d.importName(j)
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
			d.importRow(j, module, symbol, alias)
			d.mask(j, alias)
			continue
		}
		bindNamed(d, j, nameNode, module, symbol, alias)
	}
	if named {
		return
	}
	d.importRow(i, module, "", "")
	if u.nodes[i].Kind == "export_statement" {
		d.stars = append(d.stars, module)
	}
}

// webExport records the names under which a statement exports declarations of
// its own file. An export of the declaration it contains needs no record.
func (d *document) webExport(i int) {
	u := d.unit
	if clause := u.first[i]; clause > 0 && u.nodes[clause].Kind == "export_clause" {
		for j := u.first[clause]; j != 0; j = u.next[j] {
			if u.nodes[j].Kind == "export_specifier" {
				name, alias := d.importName(j)
				d.forward(j, alias, imported{node: j, nameNode: -1, name: name})
			}
		}
		return
	}
	if !u.exportsDefault(i) {
		return
	}
	name := ""
	if j := u.field(i, "value"); j >= 0 && u.nodes[j].Kind == "identifier" {
		name = u.name(j)
	} else if j := u.field(i, "declaration"); j >= 0 {
		name = u.name(u.field(j, "name"))
	}
	if name != "" {
		d.forward(i, webDefault, imported{node: i, nameNode: -1, name: name})
	}
}

func (d *document) forward(i int, alias string, to imported) {
	if d.reexports == nil {
		d.reexports = map[symbol]imported{}
	}
	key := symbol{d.owner[i], alias}
	_, taken := d.reexports[key]
	to.invalid = to.invalid || taken
	d.reexports[key] = to
}

func (u *unit) exportsDefault(i int) bool {
	return strings.HasPrefix(u.raw(i), "export default")
}

// finalizeWebExports follows exported names to the imports they were taken
// from, and drops those whose function is replaced by an assignment.
func (d *document) finalizeWebExports() {
	replaced := func(k symbol) bool {
		return slices.ContainsFunc(d.masks[k], func(m int) bool { return d.unit.constFunction(m) < 0 })
	}
	for k, to := range d.reexports {
		if to.module != "" || to.invalid {
			continue
		}
		local := symbol{k.scope, to.name}
		if imp, ok := d.imports[local]; ok {
			to.module, to.name, to.invalid = imp.module, imp.name, imp.invalid
			d.reexports[k] = to
		} else if replaced(local) {
			delete(d.reexports, k)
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
// const, or the statement that exports it as the default. It is -1 for every
// other function.
func (u *unit) webNaming(i int) int {
	if !has(webLanguages, u.file.Lang) || !has("arrow_function function_expression", u.nodes[i].Kind) || u.nodes[i].Field != "value" {
		return -1
	}
	p := u.nodes[i].Parent
	switch u.nodes[p].Kind {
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
func (u *unit) constFunction(name int) int {
	p := u.nodes[name].Parent
	if p < 0 || u.nodes[p].Kind != "variable_declarator" || u.nodes[name].Field != "name" {
		return -1
	}
	if fn := u.field(p, "value"); fn >= 0 && u.webNaming(fn) == p {
		return fn
	}
	return -1
}

// webDefinition gives a function value the name it is bound to. The statement
// around it then declares nothing more by that name.
func (u *unit) webDefinition(i int, tag Declaration) (Declaration, bool) {
	switch u.nodes[i].Kind {
	case "arrow_function", "function_expression":
		switch p := u.webNaming(i); {
		case p < 0:
		case u.nodes[p].Kind == "export_statement":
			return Declaration{Name: webDefault, Kind: "function"}, true
		default:
			return Declaration{Name: u.name(u.field(p, "name")), Kind: "function"}, true
		}
	case "variable_declarator":
		return tag, u.constFunction(u.first[i]) < 0
	case "lexical_declaration":
		for c := u.first[i]; c != 0; c = u.next[c] {
			if name := u.first[c]; name > 0 && u.name(name) == tag.Name && u.constFunction(name) >= 0 {
				return tag, false
			}
		}
	}
	return tag, true
}

func (u *unit) webExported(i int) bool {
	p := u.nodes[i].Parent
	if naming := u.webNaming(i); naming >= 0 {
		if p = naming; u.nodes[p].Kind == "variable_declarator" {
			p = u.nodes[u.nodes[p].Parent].Parent
		}
		return u.nodes[p].Kind == "export_statement"
	}
	if u.nodes[i].Kind == "variable_declarator" && p >= 0 {
		p = u.nodes[p].Parent
	}
	return p >= 0 && u.nodes[p].Kind == "export_statement" && !u.exportsDefault(p)
}

// webShadowed reports a name that holds another value by the time of site.
func (u *unit) webShadowed(masks []int, site int) bool {
	return slices.ContainsFunc(masks, func(m int) bool { return m <= site && u.constFunction(m) < 0 })
}

// webBlocks are the statements that end the scope of a declaration in them.
const webBlocks = "statement_block switch_case switch_default for_statement for_in_statement"

// webVisible reports whether a bare name at site can mean declaration i.
func (u *unit) webVisible(i, site int) bool {
	statement := i
	switch u.nodes[i].Kind {
	case "method_definition":
		return false
	case "arrow_function", "function_expression":
		naming := u.webNaming(i)
		if naming < 0 {
			return withinNode(u, site, i)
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

// webExports finds what modules export by following explicit re-exports. It
// never chooses through an unresolved module, an omitted file that could define
// the same module, or a competing declaration.
type webExports struct {
	origins     origins
	noteLeftOut func(lang, set string)
	lang        string
	// passed holds the files whose export * were already followed.
	passed map[string]bool
}

// find looks for the export name of the module that a specifier in the file
// from refers to.
func (w *webExports) find(from, specifier, name string, hops int) ([]decl, relation.UnresolvedCallReason) {
	if hops >= MaxCandidates {
		return nil, relation.ReasonReexportLimit
	}
	to := w.origins.locate(w.lang, from, specifier)
	switch to.place {
	case placeHere:
	case placeUnread:
		w.noteLeftOut(w.lang, to.name)
		return nil, relation.ReasonOriginLeftOut
	case placeOutsideScope:
		return nil, relation.ReasonOutsideScope
	default:
		return nil, relation.ReasonAmbiguousModule
	}
	matched, cert, leftOutSet := w.origins.moduleOrigins(w.lang, to.name)
	switch {
	case cert == uncertainLeftOut:
		w.noteLeftOut(w.lang, leftOutSet)
		return nil, relation.ReasonOriginLeftOut
	case cert == uncertainOutsideScope:
		return nil, relation.ReasonOutsideScope
	case cert != certain || len(matched) != 1:
		return nil, relation.ReasonAmbiguousModule
	}
	return w.exported(matched[0], name, hops)
}

// exported looks for an export name in the module origin.
func (w *webExports) exported(origin decl, name string, hops int) ([]decl, relation.UnresolvedCallReason) {
	direct := w.origins.originDecls(origin, name)
	to, ok := w.origins.originReexport(origin, name)
	switch {
	case !ok:
		visible := slices.DeleteFunc(direct, func(dec decl) bool { return !dec.exported })
		if len(visible) == 0 && name != "" && name != webDefault {
			return w.behindStars(origin, name, hops+1)
		}
		return visible[:min(len(visible), MaxCandidates+1)], relation.ReasonImportBinding
	case to.invalid:
		return nil, relation.ReasonAmbiguousModule
	case to.module == "":
		return w.origins.originDecls(origin, to.name), relation.ReasonImportBinding
	case slices.ContainsFunc(direct, func(dec decl) bool { return dec.exported }):
		return nil, relation.ReasonConflictingExport
	}
	return w.find(origin.file, to.module, to.name, hops+1)
}

// behindStars looks through every export * of a module. In a program that runs,
// at most one of them supplies the name.
func (w *webExports) behindStars(origin decl, name string, hops int) ([]decl, relation.UnresolvedCallReason) {
	if w.passed[origin.file] {
		return nil, relation.ReasonImportBinding
	}
	w.passed[origin.file] = true
	var found []decl
	basis := relation.ReasonImportBinding
	for _, module := range w.origins.originStars(origin) {
		decls, reason := w.find(origin.file, module, name, hops)
		for _, dec := range decls {
			if !slices.ContainsFunc(found, func(have decl) bool { return have.file == dec.file && have.index == dec.index }) {
				found = append(found, dec)
			}
		}
		if len(decls) == 0 && reason != relation.ReasonImportBinding {
			basis = reason
		}
	}
	if len(found) > 0 {
		basis = relation.ReasonImportBinding
	}
	return found, basis
}

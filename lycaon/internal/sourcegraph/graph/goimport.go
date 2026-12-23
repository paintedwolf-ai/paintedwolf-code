package graph

import (
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// goImport reads one import spec. An import written without a name is known
// by the package clause of the files it names, so its binding waits for them.
func (d *document) goImport(i int) {
	importPath := d.unit.name(d.unit.field(i, "path"))
	name := d.unit.name(d.unit.field(i, "name"))
	key := symbol{0, name}
	switch _, taken := d.imports[key]; {
	case importPath == "":
		d.gap(i, "imports", "unsupported_import")
		return
	case name == "":
		d.goImports = append(d.goImports, importPath)
		d.goImportNodes = append(d.goImportNodes, i)
	case name == "_" || name == ".":
	default:
		if taken {
			d.gap(i, "imports", "duplicate_binding")
		}
		d.imports[key] = imported{node: i, nameNode: -1, invalid: taken, module: importPath}
	}
	if d.analysis.request["imports"] || d.analysis.request["edges"] {
		d.goImportRow(i, importPath, name)
	}
}

// goImportRow records which package an import names: the directory whose
// files share it.
func (d *document) goImportRow(i int, importPath, name string) {
	o := d.analysis.origins
	var target any
	resolution, gap := "unresolved", "unresolved_import"
	to := o.locate("go", d.unit.file.Path, importPath)
	switch dir := to.name; to.place {
	case placeHere:
		files, cert, _ := o.goPackage(dir)
		if cert != certain || len(files) == 0 {
			break
		}
		clause, ok := goImportable(files)
		if !ok {
			resolution, gap = "ambiguous", "ambiguous_import"
			break
		}
		resolution, gap, target = "resolved", "", dir
		if name == "" {
			name = clause
		}
		for _, f := range files {
			if f.pkg == clause && !isGoTest(f.path) {
				d.analysis.emit("edges", d.ids[i], f.root, relation.EdgeImports, "proven", d.ids[i])
			}
		}
	case placeNoModule:
		gap = "missing_manifest"
	case placeUnread:
		gap = "unread_manifest"
	default:
	}
	if gap != "" {
		d.gap(i, "imports", gap)
	}
	d.analysis.emit("imports", d.ids[i], d.unit.file.Path, int64(d.unit.nodes[i].Line), importPath, "", nullable(name), target, nullable(to.requirement), resolution)
}

// bindGoImport finds the function that ref names as package.function. Of the
// imports without a name of their own, the one whose files carry that package
// clause is meant. No other package in scope can have it.
func bindGoImport(o origins, noteLeftOut func(lang, set string), from caller, ref deferredRef) ([]decl, relation.UnresolvedCallReason) {
	paths := from.goImports
	if ref.module != "" {
		paths = []string{ref.module}
	}
	basis := relation.ReasonUnresolvedTarget
	leftOut := ""
	for _, importPath := range paths {
		to := o.locate("go", from.path, importPath)
		if to.place == placeUnread {
			leftOut = to.name
			continue
		}
		if basis == relation.ReasonUnresolvedTarget {
			basis = relation.ReasonImportBinding
		}
		if to.place != placeHere {
			continue
		}
		dir := to.name
		files, cert, set := o.goPackage(dir)
		switch cert {
		case uncertainLeftOut:
			leftOut = set
			continue
		case uncertainOutsideScope:
			basis = relation.ReasonOutsideScope
			continue
		default:
		}
		clause, ok := goImportable(files)
		if !ok {
			if len(files) > 0 {
				basis = relation.ReasonAmbiguousImport
			}
			continue
		}
		if ref.module == "" && clause != ref.pkg {
			continue
		}
		found, _, _ := o.goPackageFunctions(dir, clause, ref.name)
		return goVisible(found, from.path, dir), relation.ReasonImportBinding
	}
	if leftOut != "" {
		noteLeftOut("go", leftOut)
		return nil, relation.ReasonOriginLeftOut
	}
	return nil, basis
}

// goVisible drops the declarations of test files, which only the tests of the
// same directory are compiled with.
func goVisible(found []decl, from, dir string) []decl {
	if isGoTest(from) && path.Dir(from) == dir {
		return found
	}
	return slices.DeleteFunc(slices.Clone(found), func(dec decl) bool { return isGoTest(dec.file) })
}

// goBlocks are the nodes that end the scope of a name declared in them, and
// goFunctionNodes those that end the scope of their parameters.
const (
	goBlocks        = "block if_statement for_statement expression_switch_statement type_switch_statement communication_case expression_case default_case type_case source_file"
	goFunctionNodes = "function_declaration method_declaration func_literal function_type method_elem method_spec"
)

// goLocals masks the names that a node declares for part of a function.
func (d *document) goLocals(i int) {
	u := d.unit
	list := -1
	switch u.nodes[i].Kind {
	case "parameter_declaration", "variadic_parameter_declaration", "var_spec", "const_spec":
		for c := u.first[i]; c != 0; c = u.next[c] {
			if u.nodes[c].Field == "name" && isName(u.nodes[c].Kind) {
				d.mask(c, u.name(c))
			}
		}
	case "short_var_declaration", "range_clause", "receive_statement":
		list = u.field(i, "left")
	case "type_switch_statement":
		list = u.field(i, "alias")
	}
	if list < 0 {
		return
	}
	if isName(u.nodes[list].Kind) {
		d.mask(list, u.name(list))
	}
	for c := u.first[list]; c != 0; c = u.next[c] {
		if isName(u.nodes[c].Kind) {
			d.mask(c, u.name(c))
		}
	}
}

// goShadowed reports whether a masked name is in scope at site: from the end
// of its declaration to the end of the enclosing block, or anywhere in the file
// for a name of the package.
func (u *unit) goShadowed(masks []int, site int) bool {
	return slices.ContainsFunc(masks, func(mask int) bool {
		decl := u.ancestor(mask, "parameter_declaration variadic_parameter_declaration short_var_declaration range_clause receive_statement type_switch_statement var_spec const_spec")
		if decl < 0 {
			return false
		}
		start, block := u.nodes[decl].End, decl
		switch u.nodes[decl].Kind {
		case "parameter_declaration", "variadic_parameter_declaration":
			block = u.ancestor(decl, goFunctionNodes)
		case "type_switch_statement":
			if value := u.field(decl, "value"); value >= 0 {
				start = u.nodes[value].End
			}
		default:
			block = u.ancestor(decl, goBlocks)
		}
		if block <= 0 {
			return true
		}
		at := u.nodes[site].Start
		return start <= at && at < u.nodes[block].End
	})
}

// goImportNamed is the import without a name of its own by which the file
// refers to package pkg, or -1. A package outside the inventory shows no
// package clause, and is known by the name that Go's own tools assume for its
// path.
func (d *document) goImportNamed(pkg string) int {
	o := d.analysis.origins
	var unseen []int
	for k, importPath := range d.goImports {
		to := o.locate("go", d.unit.file.Path, importPath)
		if to.place == placeHere {
			if files, _, _ := o.goPackage(to.name); len(files) > 0 {
				if clause, ok := goImportable(files); ok && clause == pkg {
					return d.goImportNodes[k]
				}
				continue
			}
		}
		unseen = append(unseen, k)
	}
	found := -1
	for _, k := range unseen {
		if goAssumedName(d.goImports[k]) != pkg {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = d.goImportNodes[k]
	}
	return found
}

// goAssumedName is the package name that goimports and gopls assume for an
// import path: its last element, without a major version, a go- prefix, or
// what follows the first character that no name can have.
func goAssumedName(importPath string) string {
	base := path.Base(importPath)
	if len(base) > 1 && base[0] == 'v' && strings.Trim(base[1:], "0123456789") == "" {
		if dir := path.Dir(importPath); dir != "." {
			base = path.Base(dir)
		}
	}
	base = strings.TrimPrefix(base, "go-")
	if i := strings.IndexFunc(base, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }); i >= 0 {
		base = base[:i]
	}
	return base
}

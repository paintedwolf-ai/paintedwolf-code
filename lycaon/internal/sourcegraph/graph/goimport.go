package graph

import (
	"go/token"
	"path"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// goImport reads one import spec. An import written without a name is known
// by the package clause of the files it names, so its binding waits for them.
func goImport(d *document, i int) {
	importPath := d.unit.name(d.unit.field(i, "path"))
	name := d.unit.name(d.unit.field(i, "name"))
	key := symbol{0, name}
	switch _, taken := d.links.imports[key]; {
	case importPath == "":
		d.gap(i, "imports", "unsupported_import")
		return
	case name == "":
		d.links.goImports = append(d.links.goImports, implicitGoImport{path: importPath, node: i})
	case name == "_" || name == ".":
	default:
		if taken {
			d.gap(i, "imports", "duplicate_binding")
		}
		d.links.imports[key] = imported{node: i, nameNode: -1, invalid: taken, module: importPath}
	}
	if d.analysis.alone {
		d.links.bound = append(d.links.bound, boundImport{node: i, module: importPath, alias: name})
	} else if d.analysis.request["imports"] || d.analysis.request["edges"] {
		row := goImportRow(d.analysis.origins, d.unit.file, importPath, name, func(root string) {
			d.analysis.emit("edges", d.ids[i], root, relation.EdgeImports, "proven", d.ids[i])
		})
		row.emit(d.analysis, d.unit.file, d.ids[i], d.unit.nodes[i], func(reason string) { d.gap(i, "imports", reason) })
	}
}

func goImportRow(o origins, file File, importPath, name string, edge func(string)) importResult {
	to := o.locate("go", file.Path, importPath)
	r := importResult{module: importPath, alias: name, requirement: to.requirement, gap: "unresolved_import"}
	switch dir := to.name; to.place {
	case placeHere:
		files, cert, _ := o.goPackage(dir)
		if cert != certain || len(files) == 0 {
			break
		}
		clause, ok := goImportable(files)
		if !ok {
			r.gap = "ambiguous_import"
			break
		}
		r.gap, r.target = "", dir
		if name == "" {
			r.alias = clause
		}
		if edge != nil {
			for _, f := range files {
				if f.pkg == clause && !isGoTest(f.path) {
					edge(f.root)
				}
			}
		}
	case placeNoModule:
		r.gap = "missing_manifest"
	case placeUnread:
		r.gap = "unread_manifest"
	case placeElsewhere:
	}
	return r
}

// bindGoImport finds the function that ref names as package.function. Of the
// imports without a name of their own, the one whose files carry that package
// clause is meant. No other package in scope can have it.
func bindGoImport(o origins, noteLeftOut func(lang, set string), from caller, ref deferredRef) ([]decl, relation.UnresolvedCallReason) {
	paths := from.goImports
	if ref.module != "" {
		paths = []implicitGoImport{{path: ref.module}}
	}
	basis := relation.ReasonUnresolvedTarget
	leftOut := ""
	for _, imp := range paths {
		importPath := imp.path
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
		tested := isGoTest(from.path) && path.Dir(from.path) == dir
		found, cert, set := o.goPackageFunctions(dir, clause, ref.name, tested)
		if cert == uncertainLeftOut {
			leftOut = set
			break
		}
		return goVisible(found, from.path, dir, true), relation.ReasonImportBinding
	}
	if leftOut != "" {
		noteLeftOut("go", leftOut)
		return nil, relation.ReasonOriginLeftOut
	}
	return nil, basis
}

// goVisible keeps the declarations available to a caller inside or outside the package. Only the
// tests of the same directory are compiled with its test files.
func goVisible(found []decl, from, dir string, imported bool) []decl {
	tested := isGoTest(from) && path.Dir(from) == dir
	return slices.DeleteFunc(slices.Clone(found), func(dec decl) bool {
		return imported && !token.IsExported(dec.name) || isGoTest(dec.file) && !tested
	})
}

// goBlocks are the nodes that end the scope of a name declared in them, and
// goFunctionNodes those that end the scope of their parameters.
const (
	goBlocks        = "block if_statement for_statement expression_switch_statement type_switch_statement communication_case expression_case default_case type_case source_file"
	goFunctionNodes = "function_declaration method_declaration func_literal function_type method_elem method_spec"
)

// goLocals masks the names that a node declares for part of a function.
func goLocals(d *document, i int) {
	u := d.unit
	list := -1
	switch u.nodes[i].Kind {
	case "parameter_declaration", "variadic_parameter_declaration", "var_spec", "const_spec":
		for c := u.first[i]; c != 0; c = u.next[c] {
			if u.nodes[c].Field == "name" && isName(u.nodes[c].Kind) {
				d.links.mask(d.scope[c], c, u.name(c))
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
		d.links.mask(d.scope[list], list, u.name(list))
	}
	for c := u.first[list]; c != 0; c = u.next[c] {
		if isName(u.nodes[c].Kind) {
			d.links.mask(d.scope[c], c, u.name(c))
		}
	}
}

// goShadowed reports whether a masked name is in scope at site: from the end
// of its declaration to the end of the enclosing block, or anywhere in the file
// for a name of the package.
func goShadowed(u *unit, masks []int, site int) bool {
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

// goImportNamed is the import without a name of its own whose files carry the
// package clause pkg, or -1. For a package outside the inventory only its own
// project knows the clause.
func goImportNamed(o origins, from caller, pkg string) int {
	for _, imp := range from.goImports {
		to := o.locate("go", from.path, imp.path)
		if to.place != placeHere {
			continue
		}
		files, _, _ := o.goPackage(to.name)
		if clause, ok := goImportable(files); ok && clause == pkg {
			return imp.node
		}
	}
	return -1
}

// goPackageDeclares reports whether a file of the same package declares name.
func goPackageDeclares(d *document, name string) bool {
	return slices.ContainsFunc(d.analysis.goFiles[path.Dir(d.unit.file.Path)], func(f goFile) bool {
		return f.pkg == d.packageName && len(d.analysis.docByPath[f.path].symbols[symbol{0, name}]) > 0
	})
}

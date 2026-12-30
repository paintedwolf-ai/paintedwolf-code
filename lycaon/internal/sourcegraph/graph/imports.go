package graph

import (
	"cmp"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// moduleBindings holds the names a file brings into scope or exposes to
// other modules. Unnamed Go imports bind only after reading the package.
type moduleBindings struct {
	imports   map[symbol]imported
	masks     map[symbol][]int
	reexports map[symbol]imported
	stars     []string
	bound     []boundImport
	goImports []implicitGoImport
}

type implicitGoImport struct {
	path string
	node int
}

func newModuleBindings() moduleBindings {
	return moduleBindings{imports: map[symbol]imported{}, masks: map[symbol][]int{}}
}

type imported struct {
	node, nameNode int
	invalid        bool
	module         string
	name           string
	origins        []decl
	// arity is the number of arguments the import lists with the name.
	arity   int
	counted bool
}

// boundImport is one import as its file writes it, or a form of import that
// is not read.
type boundImport struct {
	node           int
	module         string
	name, alias    string
	invalid, local bool
	problem        string
}

func loadImport(d *document, i int) {
	if loadLanguageImport(d, i) {
		return
	}
	switch d.unit.nodes[i].Kind {
	case "import_from_statement":
		module := d.unit.field(i, "module_name")
		if module < 0 {
			d.gap(i, "imports", "unsupported_import")
			return
		}
		for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
			if j == module {
				continue
			}
			name, alias := importName(d, j)
			bindNamed(d, j, -1, relativeImport(d, d.unit.name(module)), name, alias)
		}
	case "export_statement":
		if has(webLanguages, d.unit.file.Lang) {
			webImport(d, i)
		}
	case "import_statement":
		if d.unit.file.Lang == "python" {
			for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
				name, alias := importName(d, j)
				bindNamed(d, j, -1, name, "", alias)
			}
		} else if has(webLanguages, d.unit.file.Lang) {
			webImport(d, i)
		}
	case "call_expression", "variable_declarator":
		if has(webLanguages, d.unit.file.Lang) {
			webLoad(d, i)
		}
	case "assignment_expression":
		if has(webLanguages, d.unit.file.Lang) {
			commonExports(d, i)
		}
	case "import_spec":
		goImport(d, i)
	case "use_declaration":
		if !has(crateLanguages, d.unit.file.Lang) {
			return
		}
		if j := d.unit.field(i, "argument"); j >= 0 {
			useCrateTree(d, i, j, "")
		} else {
			d.gap(i, "imports", "unsupported_import")
		}
	case "import_declaration", "import_header":
		if !has("java kotlin", d.unit.file.Lang) {
			return
		}
		text := strings.TrimSuffix(strings.TrimSpace(d.unit.raw(i)), ";")
		parts := strings.Fields(text)
		if len(parts) < 2 {
			return
		}
		name := parts[1]
		if len(parts) >= 3 && name == "static" {
			name = parts[2]
		}
		k := strings.LastIndex(name, ".")
		if k < 0 {
			return
		}
		alias := name[k+1:]
		if len(parts) > 3 && parts[len(parts)-2] == "as" {
			alias = parts[len(parts)-1]
		}
		bindNamed(d, i, lastNamedLeaf(d.unit, i, name[k+1:]), name[:k], name[k+1:], alias)
	}
}

func importName(d *document, j int) (string, string) {
	alias := d.unit.name(d.unit.field(j, "alias"))
	name := d.unit.name(d.unit.field(j, "name", "path"))
	if name == "" {
		name = d.unit.name(j)
	}
	if alias == "" {
		alias = name
	}
	return name, alias
}

func relativeImport(d *document, m string) string {
	if !strings.HasPrefix(m, ".") {
		return m
	}
	pkg := d.module
	if pkg == "" {
		pkg = moduleName(d.unit.file)
	}
	if path.Base(d.unit.file.Path) != "__init__.py" {
		if k := strings.LastIndexByte(pkg, '.'); k >= 0 {
			pkg = pkg[:k]
		} else {
			pkg = ""
		}
	}
	rest := strings.TrimLeft(m, ".")
	for range len(m) - len(rest) - 1 {
		if k := strings.LastIndexByte(pkg, '.'); k >= 0 {
			pkg = pkg[:k]
		} else {
			pkg = ""
		}
	}
	if pkg == "" {
		return ""
	}
	if rest == "" {
		return pkg
	}
	return pkg + "." + rest
}

func bindNamed(d *document, i, nameNode int, module, name, alias string) {
	matched := importRow(d, i, module, name, alias)
	invalid := module == "" || alias == "" || alias == "*"
	if invalid {
		matched = nil
	}
	imp := imported{node: i, nameNode: nameNode, invalid: invalid, module: module, name: name, origins: matched}
	if has("export_specifier namespace_export", d.unit.nodes[i].Kind) {
		d.links.forward(d.owner[i], alias, imp)
		return
	}
	if d.unit.file.Lang == "rust" && crateReexports(d.unit, i) {
		d.links.forward(d.owner[i], alias, imp)
	}
	key := symbol{d.scope[i], alias}
	if _, ok := d.links.imports[key]; ok {
		imp.invalid, imp.origins = true, nil
		d.gap(i, "imports", "duplicate_binding")
	}
	d.links.imports[key] = imp
}

// importRow reports an import of a module, or of the member name in it, and
// returns the module's origins.
func importRow(d *document, i int, module, name, alias string) []decl {
	matched, cert, to := importOrigins(d, module)
	if d.analysis.alone {
		d.links.bound = append(d.links.bound, boundImport{node: i, module: module, name: name, alias: alias, local: len(matched) > 0})
		return matched
	}
	row := importedModule(module, name, alias, matched, cert, to)
	if row.target != "" {
		d.analysis.emit("edges", d.ids[i], matched[0].id, relation.EdgeImports, "proven", d.ids[i])
	}
	row.emit(d.analysis, d.unit.file, d.ids[i], d.unit.nodes[i], func(reason string) { d.gap(i, "imports", reason) })
	return matched
}

type importResult struct {
	module, name, alias string
	target, requirement string
	gap                 string
}

func importedModule(module, name, alias string, matched []decl, cert certainty, to importTarget) importResult {
	r := importResult{module: cmp.Or(to.module, module), name: name, alias: alias, requirement: to.requirement}
	switch {
	case cert == certain && len(matched) == 1:
		r.target = matched[0].file
	case cert == uncertainAmbiguous || len(matched) > 1:
		r.gap = "ambiguous_import"
	default:
		r.gap = "unresolved_import"
	}
	return r
}

func (r importResult) emit(a *analysis, f File, id string, n Node, gap func(string)) {
	resolution := "resolved"
	if r.gap != "" {
		gap(r.gap)
		resolution = "unresolved"
		if r.gap == "ambiguous_import" {
			resolution = "ambiguous"
		}
	}
	a.emit("imports", id, f.Path, int64(n.Line), r.module, r.name, nullable(r.alias), nullable(r.target), nullable(r.requirement), resolution)
}

func (m *moduleBindings) forward(owner int, alias string, to imported) {
	if m.reexports == nil {
		m.reexports = map[symbol]imported{}
	}
	key := symbol{owner, alias}
	_, taken := m.reexports[key]
	to.invalid = to.invalid || taken
	m.reexports[key] = to
}

func (m *moduleBindings) mask(scope, node int, name string) {
	if name == "" {
		return
	}
	key := symbol{scope, name}
	m.masks[key] = append(m.masks[key], node)
}

func lastNamedLeaf(u *unit, root int, want string) int {
	if want == "" {
		return -1
	}
	if u.first[root] == 0 && u.raw(root) == want {
		return root
	}
	found := -1
	for j := root + 1; j < len(u.nodes) && u.nodes[j].Start < u.nodes[root].End; j++ {
		if u.first[j] == 0 && u.raw(j) == want {
			found = j
		}
	}
	return found
}

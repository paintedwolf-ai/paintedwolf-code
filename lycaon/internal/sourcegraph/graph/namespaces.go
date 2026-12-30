package graph

import (
	"path"
	"strings"
)

type goFunction struct{ dir, pkg, name string }

type namespace struct{ lang, name string }

// JavaScript, TypeScript, TSX and Vue share a source-module namespace.
func moduleKey(lang, module string) namespace {
	if has("typescript tsx vue", lang) {
		lang = "javascript"
	}
	return namespace{lang, module}
}

type goFuncSlot struct {
	name  string
	index int
}

// extractDocNamespaces extracts the declared package/namespace name, all
// package/static-container exports, and Go top-level function slots for one
// document. Shared by the analysis and the stored facts.
func extractDocNamespaces(d *document) (string, []packageExport, []goFuncSlot) {
	pkg := ""
	for i := d.unit.first[0]; i != 0; i = d.unit.next[i] {
		switch d.unit.nodes[i].Kind {
		case "package_declaration", "package_header":
			if name, ok := declaredPackageName(d.unit.nodes, d.unit.text, i); ok {
				pkg = name
			}
		case "package_clause":
			pkg = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(d.unit.raw(i), "package"), ";"))
		case "groovy_package":
			pkg = d.unit.name(d.unit.first[i])
		case "package_statement":
			if d.packageName == "" {
				d.packageName = d.unit.name(d.unit.field(i, "name"))
			} else {
				d.packageName = "?"
			}
		case "list":
			if d.unit.file.Lang == "scheme" && d.unit.first[i] > 0 && d.unit.raw(d.unit.first[i]) == "define-library" {
				pkg = schemeLibraryName(d.unit, d.unit.next[d.unit.first[i]])
			}
		case "list_lit":
			if d.unit.file.Lang == "clojure" && d.unit.raw(d.unit.first[i]) == "ns" {
				pkg = d.unit.name(d.unit.next[d.unit.first[i]])
			} else if d.unit.file.Lang == "commonlisp" && d.unit.first[i] > 0 && has("defpackage in-package", forms(d.unit).head(i)) {
				pkg, _ = lispDesignator(d.unit, d.unit.next[d.unit.first[i]])
			}
		case "namespace_definition":
			pkg = d.unit.name(d.unit.field(i, "name"))
		case "namespace_declaration":
			if d.unit.file.Lang == "hack" {
				pkg = d.unit.name(d.unit.field(i, "name"))
			}
		}
	}
	var pkgs []packageExport
	add := func(name string, index int) {
		if name == "" {
			return
		}
		pkgs = append(pkgs, packageExport{name: name, index: index})
	}
	var goFns []goFuncSlot
	if d.unit.file.Lang == "go" && pkg != "" {
		for i := d.unit.first[0]; i > 0; i = d.unit.next[i] {
			b, ok := d.definitions[i]
			if !ok || d.unit.nodes[i].Kind != "function_declaration" || b.name == "init" {
				continue
			}
			goFns = append(goFns, goFuncSlot{name: b.name, index: i})
		}
	}
	if d.unit.file.Lang == "swift" {
		add(d.analysis.layout.swiftTarget(d.unit.file.Path), 0)
	}
	if d.unit.file.Lang == "perl" && d.packageName != "" && d.packageName != "?" {
		add(d.packageName, 0)
	}
	if has("kotlin scala php clojure hack scheme commonlisp", d.unit.file.Lang) {
		add(pkg, 0)
	}
	namedExports(d, add)
	for i := 1; i < len(d.unit.nodes); i++ {
		b, ok := d.definitions[i]
		if !ok || !b.container() || d.scope[i] != 0 {
			continue
		}
		switch d.unit.file.Lang {
		case "java", "groovy", "scala", "c_sharp", "kotlin":
			add(strings.TrimPrefix(pkg+"."+b.name, "."), i)
		case "elixir", "julia", "move":
			add(b.name, i)
		case "cpp":
			if d.unit.nodes[i].Kind == "namespace_definition" {
				add(b.name, i)
			}
		}
	}
	return pkg, pkgs, goFns
}

// Index declared packages and static containers independently of file names.
// The index is scoped to this immutable inventory and cannot outlive a lease.
func (a *analysis) namespaces() {
	a.goFunctions = map[goFunction][]decl{}
	a.goFiles = map[string][]goFile{}
	a.packages = map[namespace][]decl{}
	for _, d := range a.docs {
		pkg, pkgs, goFns := extractDocNamespaces(d)
		if d.unit.file.Lang == "go" && pkg != "" {
			d.packageName = pkg
			dir := path.Dir(d.unit.file.Path)
			a.goFiles[dir] = append(a.goFiles[dir], goFile{d.unit.file.Path, pkg, d.ids[0]})
			for _, g := range goFns {
				key := goFunction{dir, pkg, g.name}
				a.goFunctions[key] = append(a.goFunctions[key], d.decls[g.index])
			}
		}
		for _, p := range pkgs {
			k := namespace{d.unit.file.Lang, p.name}
			a.packages[k] = append(a.packages[k], d.decls[p.index])
		}
	}
}

// importOrigins finds what an import of module refers to, and the requirement
// that decides it. The module is named as its package names it.
func importOrigins(d *document, module string) ([]decl, certainty, importTarget) {
	if module == "" {
		return nil, certain, importTarget{}
	}
	if local := localModule(d, module); local != nil {
		return local, certain, importTarget{}
	}
	if d.analysis.alone {
		return nil, certain, importTarget{}
	}
	return locateImport(d.analysis.origins, d.unit.file, module)
}

func locateImport(o origins, file File, module string) ([]decl, certainty, importTarget) {
	if module == "" {
		return nil, certain, importTarget{}
	}
	lang := importLang(file)
	to := o.locate(lang, file.Path, module)
	if to.place != placeHere {
		return nil, certain, to
	}
	lookup := o.moduleOrigins
	if moduleIdentityOf(lang).declared() {
		lookup = o.packageOrigins
	}
	matched, cert, _ := lookup(lang, to.name, "")
	return matched, cert, to
}

// importLang is the language whose modules this file's imports name.
func importLang(file File) string {
	if file.Lang == "vue" {
		return "javascript"
	}
	return file.Lang
}

func namesModuleAt(o origins, f File, written string) bool {
	to := o.locate(f.Lang, f.Path, written)
	return to.place == placeHere && namesModule(o.moduleOrigins(f.Lang, to.name, ""))
}

// namesModule reports whether a lookup found that a path names a module, even
// when it cannot tell which file that is. The set that a lookup left out is "*"
// when nothing is known of the module.
func namesModule(matched []decl, cert certainty, leftOut string) bool {
	return len(matched) > 0 || cert == uncertainAmbiguous || cert == uncertainLeftOut && leftOut != "*"
}

// localModule is the module of that name written inline in this file.
func localModule(d *document, module string) []decl {
	if !d.usesModulePaths() {
		return nil
	}
	if d.analysis.layout.startsCrate(d.unit.file) {
		module = strings.TrimPrefix(module, "crate.")
	}
	mods := d.symbols[symbol{0, module}]
	if len(mods) != 1 || d.unit.nodes[mods[0].index].Kind != "mod_item" || d.unit.field(mods[0].index, "body") <= 0 {
		return nil
	}
	return []decl{d.decls[mods[0].index]}
}

func loadLanguageImport(d *document, i int) bool {
	switch d.unit.nodes[i].Kind {
	case "using_directive":
		if d.unit.file.Lang != "c_sharp" {
			return false
		}
		key := d.unit.field(i, "name")
		if key > 0 && d.unit.next[key] > 0 {
			bindNamed(d, i, -1, d.unit.name(d.unit.next[key]), "", d.unit.name(key))
		}
	case "import_specification":
		if d.unit.file.Lang != "dart" {
			return false
		}
		children := d.unit.children(i)
		if len(children) != 2 {
			d.gap(i, "imports", "unsupported_import")
			return true
		}
		module := dartModule(d.unit.file.Path, d.unit.name(children[0]))
		switch c := children[1]; {
		case d.unit.nodes[c].Kind == "identifier":
			bindNamed(d, i, -1, module, "", d.unit.name(c))
		case d.unit.nodes[c].Kind == "combinator" && strings.HasPrefix(d.unit.raw(c), "show"):
			// show names the only members the import binds.
			for _, n := range d.unit.children(c) {
				bindNamed(d, n, n, module, d.unit.name(n), d.unit.name(n))
			}
		default:
			d.gap(i, "imports", "unsupported_import")
		}
	case "library_export":
		if d.unit.file.Lang != "dart" {
			return false
		}
		dartExport(d, i)
	case "arrow_renamed_identifier":
		if d.unit.file.Lang != "scala" {
			return false
		}
		mod := scalaImportPath(d, i)
		if mod != "" {
			nameNode := d.unit.field(i, "name")
			bindNamed(d, i, nameNode, mod, d.unit.name(nameNode), d.unit.name(d.unit.field(i, "alias")))
		}
	case "namespace_selectors":
		if d.unit.file.Lang != "scala" {
			return false
		}
		mod := scalaImportPath(d, i)
		for c := d.unit.first[i]; mod != "" && c != 0; c = d.unit.next[c] {
			if d.unit.nodes[c].Kind == "identifier" {
				name := d.unit.name(c)
				bindNamed(d, c, c, mod, name, name)
			}
		}
	case "groovy_import":
		return groovyImport(d, i)
	case "use_clause":
		return hackImport(d, i)
	case "using_declaration":
		return cppImport(d, i)
	case "import_directive":
		return solidityImport(d, i)
	case "import_declaration":
		return swiftImport(d, i)
	case "selected_import":
		return juliaImport(d, i)
	case "use_statement":
		return perlImport(d, i)
	case "use_module_member", "use_module_members":
		return moveImport(d, i)
	case "namespace_use_clause":
		if d.unit.file.Lang != "php" || !strings.HasPrefix(d.unit.raw(d.unit.nodes[i].Parent), "use function ") {
			return false
		}
		full := d.unit.name(d.unit.first[i])
		split := strings.LastIndex(full, "\\")
		if split <= 0 {
			return true
		}
		alias := d.unit.name(d.unit.field(i, "alias"))
		if alias == "" {
			alias = full[split+1:]
		}
		bindNamed(d, i, lastNamedLeaf(d.unit, i, full[split+1:]), full[:split], full[split+1:], alias)
	default:
		return false
	}
	return true
}

func scalaImportPath(d *document, i int) string {
	root := d.unit.ancestor(i, "import_declaration")
	if root < 0 {
		return ""
	}
	var segments []string
	for j := d.unit.first[root]; j > 0; j = d.unit.next[j] {
		if d.unit.nodes[j].Field == "path" {
			segments = append(segments, d.unit.name(j))
		}
	}
	return strings.Join(segments, ".")
}

func groovyImport(d *document, i int) bool {
	if d.unit.file.Lang != "groovy" {
		return false
	}
	isStatic := false
	for c := d.unit.first[i]; c != 0; c = d.unit.next[c] {
		if d.unit.nodes[c].Kind == "modifier" && d.unit.raw(c) == "static" {
			isStatic = true
		}
	}
	if !isStatic || strings.Contains(d.unit.raw(i), "*") {
		return true
	}
	imp := d.unit.field(i, "import")
	if imp < 0 {
		return true
	}
	full := d.unit.name(imp)
	k := strings.LastIndex(full, ".")
	if k <= 0 {
		return true
	}
	parts := d.unit.children(imp)
	nameNode := -1
	if len(parts) > 0 {
		nameNode = parts[len(parts)-1]
	}
	alias := full[k+1:]
	if a := d.unit.field(i, "alias"); a >= 0 {
		alias = d.unit.name(a)
	}
	bindNamed(d, i, nameNode, full[:k], full[k+1:], alias)
	return true
}

func hackImport(d *document, i int) bool {
	if d.unit.file.Lang != "hack" {
		return false
	}
	isFunc := false
	q := -1
	for c := d.unit.first[i]; c != 0; c = d.unit.next[c] {
		switch d.unit.nodes[c].Kind {
		case "use_type":
			isFunc = d.unit.raw(c) == "function"
		case "qualified_identifier":
			q = c
		}
	}
	if !isFunc && d.unit.nodes[i].Parent >= 0 {
		for c := d.unit.first[d.unit.nodes[i].Parent]; c != 0; c = d.unit.next[c] {
			if d.unit.nodes[c].Kind == "use_type" && d.unit.raw(c) == "function" {
				isFunc = true
			}
		}
	}
	if !isFunc || q < 0 {
		return true
	}
	full := strings.TrimPrefix(d.unit.name(q), "\\")
	split := strings.LastIndex(full, "\\")
	if split <= 0 {
		return true
	}
	parts := d.unit.children(q)
	nameNode := -1
	if len(parts) > 0 {
		nameNode = parts[len(parts)-1]
	}
	alias := d.unit.name(d.unit.field(i, "alias"))
	if alias == "" {
		alias = full[split+1:]
	}
	bindNamed(d, i, nameNode, full[:split], full[split+1:], alias)
	return true
}

func cppImport(d *document, i int) bool {
	if d.unit.file.Lang != "cpp" {
		return false
	}
	q := d.unit.first[i]
	if q == 0 || d.unit.nodes[q].Kind != "qualified_identifier" {
		return true
	}
	scope, nameNode := d.unit.field(q, "scope"), d.unit.field(q, "name")
	if scope < 0 || nameNode < 0 {
		return true
	}
	mod := strings.TrimPrefix(d.unit.name(scope), "::")
	name := d.unit.name(nameNode)
	bindNamed(d, i, nameNode, mod, name, name)
	return true
}

func solidityImport(d *document, i int) bool {
	if d.unit.file.Lang != "solidity" {
		return false
	}
	source := d.unit.field(i, "source")
	if source < 0 {
		return true
	}
	src := d.unit.name(source)
	if strings.HasPrefix(src, ".") {
		src = path.Clean(path.Join(path.Dir(d.unit.file.Path), src))
	}
	mod := strings.ReplaceAll(strings.TrimSuffix(src, ".sol"), "/", ".")
	for c := d.unit.first[i]; c != 0; c = d.unit.next[c] {
		if d.unit.nodes[c].Field != "import_name" {
			continue
		}
		name := d.unit.name(c)
		alias := name
		if next := d.unit.next[c]; next != 0 && d.unit.nodes[next].Field == "alias" {
			alias = d.unit.name(next)
		}
		bindNamed(d, c, c, mod, name, alias)
	}
	return true
}

func swiftImport(d *document, i int) bool {
	if d.unit.file.Lang != "swift" {
		return false
	}
	fields := strings.Fields(strings.TrimSpace(d.unit.raw(i)))
	if len(fields) < 3 || !has("func class struct enum protocol typealias var let", fields[1]) {
		return true
	}
	ident := d.unit.first[i]
	if ident == 0 || d.unit.nodes[ident].Kind != "identifier" {
		return true
	}
	parts := d.unit.children(ident)
	if len(parts) < 2 {
		return true
	}
	var modParts []string
	for _, p := range parts[:len(parts)-1] {
		modParts = append(modParts, d.unit.name(p))
	}
	nameNode := parts[len(parts)-1]
	name := d.unit.name(nameNode)
	bindNamed(d, i, nameNode, strings.Join(modParts, "."), name, name)
	return true
}

func juliaImport(d *document, i int) bool {
	if d.unit.file.Lang != "julia" {
		return false
	}
	p := d.unit.first[i]
	if p == 0 || d.unit.nodes[p].Kind != "import_path" {
		return true
	}
	mod := strings.TrimLeft(d.unit.name(p), ".")
	for c := d.unit.next[p]; c != 0; c = d.unit.next[c] {
		switch d.unit.nodes[c].Kind {
		case "identifier":
			name := d.unit.name(c)
			bindNamed(d, c, c, mod, name, name)
		case "import_alias":
			orig := d.unit.first[c]
			if orig == 0 || d.unit.next[orig] == 0 {
				continue
			}
			bindNamed(d, c, orig, mod, d.unit.name(orig), d.unit.name(d.unit.next[orig]))
		}
	}
	return true
}

func perlImport(d *document, i int) bool {
	if d.unit.file.Lang != "perl" {
		return false
	}
	mod := d.unit.name(d.unit.field(i, "module"))
	for c := d.unit.first[i]; mod != "" && c != 0; c = d.unit.next[c] {
		if d.unit.nodes[c].Kind != "quoted_word_list" {
			continue
		}
		content := d.unit.field(c, "content")
		if content < 0 {
			continue
		}
		words := strings.Fields(d.unit.raw(content))
		for _, w := range words {
			nameNode := -1
			if len(words) == 1 && d.unit.raw(content) == w {
				nameNode = content
			}
			bindNamed(d, i, nameNode, mod, w, w)
		}
	}
	return true
}

func moveImport(d *document, i int) bool {
	if d.unit.file.Lang != "move" {
		return false
	}
	m := d.unit.first[i]
	if m == 0 || d.unit.nodes[m].Kind != "module_identity" {
		return true
	}
	mod := d.unit.name(m)
	for j := i + 1; j < len(d.unit.nodes) && d.unit.nodes[j].Start < d.unit.nodes[i].End; j++ {
		if d.unit.nodes[j].Kind != "use_member" {
			continue
		}
		memberNode := d.unit.field(j, "member")
		if memberNode < 0 {
			continue
		}
		name := d.unit.name(memberNode)
		alias := d.unit.name(d.unit.field(j, "alias"))
		for c := d.unit.first[j]; alias == "" && c != 0; c = d.unit.next[c] {
			if d.unit.nodes[c].Kind == "use_alias" {
				alias = d.unit.name(d.unit.field(c, "alias"))
			}
		}
		if alias == "" {
			alias = name
		}
		bindNamed(d, j, memberNode, mod, name, alias)
	}
	return true
}

func schemeLibraryName(u *unit, listNode int) string {
	if listNode <= 0 || u.nodes[listNode].Kind != "list" {
		return ""
	}
	var parts []string
	for c := u.first[listNode]; c != 0; c = u.next[c] {
		parts = append(parts, u.name(c))
	}
	return strings.Join(parts, ".")
}

func lispDesignator(u *unit, i int) (string, int) {
	if i <= 0 {
		return "", -1
	}
	if u.nodes[i].Kind == "kwd_lit" && u.first[i] > 0 {
		return strings.ToLower(u.name(u.first[i])), u.first[i]
	}
	return strings.ToLower(strings.TrimLeft(u.name(i), ":#'")), i
}

func isStatic(u *unit, i int) bool {
	switch u.file.Lang {
	case "java", "groovy", "c_sharp", "hack", "apex":
		for j := u.first[i]; j > 0; j = u.next[j] {
			if has("modifiers modifier static_modifier", u.nodes[j].Kind) && has(u.raw(j), "static") {
				return true
			}
		}
		return false
	case "ruby":
		return u.nodes[i].Kind == "singleton_method"
	}
	return true
}

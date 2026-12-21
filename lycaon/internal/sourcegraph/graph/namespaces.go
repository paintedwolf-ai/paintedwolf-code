package graph

import (
	"path"
	"strings"
)

type goFunction struct{ dir, pkg, name string }

type namespace struct{ lang, name string }

// Only JavaScript and TypeScript share a source-module namespace.
func moduleKey(lang, module string) namespace {
	if lang == "typescript" {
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
// non-malformed document. Shared by full analysis and file summarization.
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
		case "package_statement":
			if d.packageName == "" {
				d.packageName = d.unit.name(d.unit.field(i, "name"))
			} else {
				d.packageName = "?"
			}
		case "list_lit":
			if d.unit.file.Lang == "clojure" && d.unit.raw(d.unit.first[i]) == "ns" {
				pkg = d.unit.name(d.unit.next[d.unit.first[i]])
			}
		case "namespace_definition":
			pkg = d.unit.name(d.unit.field(i, "name"))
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
	if has("kotlin scala php clojure", d.unit.file.Lang) {
		add(pkg, 0)
	}
	for i := 1; i < len(d.unit.nodes); i++ {
		b, ok := d.definitions[i]
		if !ok || b.kind != "class" || d.owner[i] != 0 {
			continue
		}
		switch d.unit.file.Lang {
		case "java", "scala", "c_sharp", "kotlin":
			add(strings.TrimPrefix(pkg+"."+b.name, "."), i)
		case "elixir":
			add(b.name, i)
		}
	}
	return pkg, pkgs, goFns
}

// Index declared packages and static containers independently of file names.
// The index is scoped to this immutable inventory and cannot outlive a lease.
func (a *analysis) namespaces() {
	a.goFunctions = map[goFunction][]decl{}
	a.packages = map[namespace][]decl{}
	for _, d := range a.docs {
		if d.unit.malformed {
			continue
		}
		pkg, pkgs, goFns := extractDocNamespaces(d)
		if d.unit.file.Lang == "go" && pkg != "" {
			d.packageName = pkg
			for _, g := range goFns {
				key := goFunction{path.Dir(d.unit.file.Path), pkg, g.name}
				a.goFunctions[key] = append(a.goFunctions[key], d.decls[g.index])
			}
		}
		for _, p := range pkgs {
			k := namespace{d.unit.file.Lang, p.name}
			a.packages[k] = append(a.packages[k], d.decls[p.index])
		}
	}
}

func (d *document) importOrigins(module string) ([]decl, certainty, string) {
	if module == "" {
		return nil, certain, ""
	}
	if has("java c_sharp kotlin scala php elixir clojure", d.unit.file.Lang) {
		return d.analysis.origins.packageOrigins(d.unit.file.Lang, module)
	}
	if d.unit.file.Lang == "rust" {
		if mods := d.symbols[symbol{0, module}]; len(mods) == 1 && d.unit.nodes[mods[0].index].Kind == "mod_item" {
			return []decl{d.decls[mods[0].index]}, certain, ""
		}
	}
	return d.analysis.origins.moduleOrigins(d.unit.file.Lang, module)
}

func (d *document) languageImport(i int) bool {
	switch d.unit.nodes[i].Kind {
	case "using_directive":
		if d.unit.file.Lang != "c_sharp" {
			return false
		}
		key := d.unit.field(i, "name")
		if key > 0 && d.unit.next[key] > 0 {
			d.bind(i, d.unit.name(d.unit.next[key]), "", d.unit.name(key))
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
		target := d.unit.name(children[0])
		module := strings.ReplaceAll(path.Join(path.Dir(d.unit.file.Path), strings.TrimSuffix(target, ".dart")), "/", ".")
		switch c := children[1]; {
		case d.unit.nodes[c].Kind == "identifier":
			d.bind(i, module, "", d.unit.name(c))
		case d.unit.nodes[c].Kind == "combinator" && strings.HasPrefix(d.unit.raw(c), "show"):
			// show names the only members the import binds.
			for _, n := range d.unit.children(c) {
				d.bind(n, module, d.unit.name(n), d.unit.name(n))
			}
		default:
			d.gap(i, "imports", "unsupported_import")
		}
	case "arrow_renamed_identifier":
		if d.unit.file.Lang != "scala" {
			return false
		}
		root := d.unit.ancestor(i, "import_declaration")
		if root < 0 {
			return true
		}
		var segments []string
		for j := d.unit.first[root]; j > 0; j = d.unit.next[j] {
			if d.unit.nodes[j].Field == "path" {
				segments = append(segments, d.unit.name(j))
			}
		}
		d.bind(i, strings.Join(segments, "."), d.unit.name(d.unit.field(i, "name")), d.unit.name(d.unit.field(i, "alias")))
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
		d.bind(i, full[:split], full[split+1:], alias)
	default:
		return false
	}
	return true
}

func (u *unit) isStatic(i int) bool {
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

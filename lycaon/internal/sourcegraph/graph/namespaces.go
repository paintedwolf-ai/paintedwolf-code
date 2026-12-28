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

// Index declared packages and static containers independently of file names.
// The index is scoped to this immutable inventory and cannot outlive a lease.
func (a *analysis) namespaces() {
	a.goFunctions = map[goFunction][]binding{}
	a.packages = map[namespace][]binding{}
	for _, d := range a.docs {
		if d.unit.malformed {
			continue
		}
		pkg := ""
		for i := d.unit.first[0]; i != 0; i = d.unit.next[i] {
			switch d.unit.nodes[i].Kind {
			case "package_declaration", "package_header", "package_clause":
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
		add := func(name string, index int) {
			if name == "" {
				return
			}
			k := namespace{d.unit.file.Lang, name}
			a.packages[k] = append(a.packages[k], d.definitions[index])
		}
		if d.unit.file.Lang == "go" && pkg != "" {
			d.packageName = pkg
			for i := d.unit.first[0]; i > 0; i = d.unit.next[i] {
				b, ok := d.definitions[i]
				if !ok || d.unit.nodes[i].Kind != "function_declaration" || b.name == "init" {
					continue
				}
				key := goFunction{path.Dir(d.unit.file.Path), pkg, b.name}
				a.goFunctions[key] = append(a.goFunctions[key], b)
			}
		}
		if has("kotlin scala php clojure", d.unit.file.Lang) {
			add(pkg, 0)
		}
		for i := 1; i < len(d.unit.nodes); i++ {
			b, ok := d.definitions[i]
			if !ok || b.kind != "class" || d.enclosing[i] != 0 {
				continue
			}
			switch d.unit.file.Lang {
			case "java", "scala", "c_sharp", "kotlin":
				add(strings.TrimPrefix(pkg+"."+b.name, "."), i)
			case "elixir":
				add(b.name, i)
			}
		}
	}
}

type pathState uint8

const (
	pathAbsent pathState = iota
	pathUnusable
	pathUsable
)

// resolvePathOrigins selects candidate origins across paths using a single
// three-state path lookup. Any pathUnusable candidate marks the result
// incomplete so a malformed, recovered, or omitted file never looks absent.
func resolvePathOrigins[T any](paths []string, incomplete bool, lookup func(string) (T, pathState)) ([]T, bool) {
	if len(paths) == 0 {
		return nil, !incomplete
	}
	var matched []T
	complete := !incomplete
	for _, p := range paths {
		v, state := lookup(p)
		switch state {
		case pathAbsent:
		case pathUnusable:
			complete = false
		case pathUsable:
			matched = append(matched, v)
		}
	}
	return matched, complete
}

func (a *analysis) lookupPath(p string) (*document, pathState) {
	if a.missingPaths[p] {
		return nil, pathUnusable
	}
	d, ok := a.byPath[p]
	if !ok {
		return nil, pathAbsent
	}
	if d == nil || d.unit.malformed {
		return nil, pathUnusable
	}
	return d, pathUsable
}

// moduleOrigins returns the read documents defining module for lang and
// whether those documents are all that could define it.
func (a *analysis) moduleOrigins(lang, module string) ([]binding, bool) {
	k := moduleKey(lang, module)
	var origins []binding
	for _, candidate := range a.modules[k] {
		if candidate.unit.malformed {
			continue
		}
		origins = append(origins, candidate.definitions[0])
		if len(origins) > MaxCandidates {
			break
		}
	}
	return origins, !a.incomplete && !a.missingModules[k]
}

func isGoTestFile(p string) bool {
	return strings.HasSuffix(p, "_test.go")
}

// goPackageEligible is the single Go package-membership decision governing
// both external imports (caller == nil) and same-package local lookups
// (caller != nil). Imports see only non-test production files; production
// files see only production files of the same declared package; test files
// see files of their own declared package (in-package tests see production and
// in-package test files; external *_test packages see only *_test files locally
// and reach production through imports).
func goPackageEligible(caller, candidate *document) bool {
	if candidate == nil || candidate.unit.malformed || candidate.unit.file.Lang != "go" {
		return false
	}
	if caller == nil {
		return !isGoTestFile(candidate.unit.file.Path) && !strings.HasSuffix(candidate.packageName, "_test")
	}
	if caller.packageName == "" || candidate.packageName != caller.packageName {
		return false
	}
	return isGoTestFile(caller.unit.file.Path) || !isGoTestFile(candidate.unit.file.Path)
}

func (a *analysis) goDirComplete(dir string, includeTests bool) bool {
	if a.incomplete || a.missingGoDirs[dir] {
		return false
	}
	return !includeTests || !a.missingGoTestDirs[dir]
}

// goPackageOrigins returns the import-eligible Go documents in dir
// (slash-separated, or "." for the repo root) and whether no omitted or
// malformed non-test Go file could also belong to dir.
func (a *analysis) goPackageOrigins(dir string) ([]binding, bool) {
	var origins []binding
	for _, candidate := range a.goDirs[dir] {
		if !goPackageEligible(nil, candidate) {
			continue
		}
		origins = append(origins, candidate.definitions[0])
		if len(origins) > MaxCandidates {
			break
		}
	}
	return origins, a.goDirComplete(dir, false)
}

// goLocalFunctions returns same-package Go function bindings visible to caller
// and whether the directory is complete for caller's membership scope.
func (a *analysis) goLocalFunctions(caller *document, name string) ([]binding, bool) {
	dir := path.Dir(caller.unit.file.Path)
	if !a.goDirComplete(dir, isGoTestFile(caller.unit.file.Path)) {
		return nil, false
	}
	var out []binding
	for _, b := range a.goFunctions[goFunction{dir, caller.packageName, name}] {
		if goPackageEligible(caller, b.doc) {
			out = append(out, b)
		}
	}
	return out, true
}

// pathOrigins resolves an import strictly by its candidate repo paths through
// the shared three-state path lookup.
func (a *analysis) pathOrigins(paths []string) ([]binding, bool) {
	docs, complete := resolvePathOrigins(paths, a.incomplete, a.lookupPath)
	var origins []binding
	for _, doc := range docs {
		origins = append(origins, doc.definitions[0])
	}
	return origins, complete
}

// importOrigins is the single place answering which files define an imported
// module and whether that set is complete. When paths is non-nil, lookup is
// strictly path-based (for Go, paths[0] is the slash-separated directory; for
// other languages, paths are exact candidate file paths, with an empty non-nil
// slice representing an unresolvable bare specifier).
func (d *document) importOrigins(module string, paths []string) ([]binding, bool) {
	if paths != nil {
		if d.unit.file.Lang == "go" {
			if len(paths) != 1 || paths[0] == "" {
				return nil, !d.analysis.incomplete
			}
			return d.analysis.goPackageOrigins(paths[0])
		}
		return d.analysis.pathOrigins(paths)
	}
	if module == "" {
		return nil, true
	}
	if has("java c_sharp kotlin scala php elixir clojure", d.unit.file.Lang) {
		return d.analysis.packages[namespace{d.unit.file.Lang, module}], !d.analysis.incomplete && !d.analysis.missingLangs[d.unit.file.Lang]
	}
	if d.unit.file.Lang == "rust" {
		if mods := d.symbols[symbol{0, module}]; len(mods) == 1 && d.unit.nodes[mods[0].index].Kind == "mod_item" {
			return mods, true
		}
	}
	return d.analysis.moduleOrigins(d.unit.file.Lang, module)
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
		candidates, module := resolveDartImportPaths(d.unit.file.Path, d.unit.name(children[0]))
		switch c := children[1]; {
		case d.unit.nodes[c].Kind == "identifier":
			d.bindWithPaths(i, module, candidates, "", false, "", d.unit.name(c))
		case d.unit.nodes[c].Kind == "combinator" && strings.HasPrefix(d.unit.raw(c), "show"):
			// show names the only members the import binds.
			for _, n := range d.unit.children(c) {
				d.bindWithPaths(n, module, candidates, "", false, d.unit.name(n), d.unit.name(n))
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

func resolveDartImportPaths(filePath, target string) (candidates []string, displayModule string) {
	if strings.Contains(target, ":") {
		return []string{}, target
	}
	cleaned := path.Clean(path.Join(path.Dir(filePath), target))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return []string{}, ""
	}
	if strings.HasSuffix(cleaned, ".dart") {
		candidates = []string{cleaned}
	} else {
		candidates = []string{cleaned + ".dart"}
	}
	return candidates, strings.ReplaceAll(strings.TrimSuffix(cleaned, ".dart"), "/", ".")
}

func (d *document) static(b binding) bool {
	switch d.unit.file.Lang {
	case "java", "groovy", "c_sharp", "hack", "apex":
		for j := b.doc.unit.first[b.index]; j > 0; j = b.doc.unit.next[j] {
			if has("modifiers modifier static_modifier", b.doc.unit.nodes[j].Kind) && has(b.doc.unit.raw(j), "static") {
				return true
			}
		}
		return false
	case "ruby":
		return b.doc.unit.nodes[b.index].Kind == "singleton_method"
	}
	return true
}

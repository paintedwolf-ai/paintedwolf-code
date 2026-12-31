package graph

import (
	"path"
	"strings"
)

// Python's from-import reads an attribute first. Only a package with an
// inert initializer proves that the attribute must come from a submodule.
// Keep these facts file-local. Module uniqueness belongs to the snapshot.
type pythonModule uint8

const (
	pythonUnknown pythonModule = iota
	pythonSource
	pythonPackage
	pythonInert
)

func (u *unit) pythonModule() pythonModule {
	if u.file.Lang != "python" || u.malformed || !strings.HasSuffix(u.file.Path, ".py") ||
		strings.Contains(strings.TrimSuffix(u.file.Path, ".py"), ".") {
		return pythonUnknown
	}
	if !strings.HasSuffix(u.file.Path, "/__init__.py") {
		return pythonSource
	}
	for i := u.first[0]; i != 0; i = u.next[i] {
		// A bare literal may be the direct child or the sole child of
		// expression_statement. Never descend through tuples or calls.
		j := i
		if u.nodes[i].Kind == "expression_statement" {
			j = u.first[i]
			if j == 0 || u.next[j] != 0 {
				return pythonPackage
			}
		}
		if u.nodes[j].Kind == "string" && strings.IndexAny(u.raw(j), "\"'") == 0 {
			continue
		}
		if !has("comment pass_statement", u.nodes[j].Kind) && u.raw(j) != "pass" {
			return pythonPackage
		}
	}
	return pythonInert
}

type pythonExternal struct {
	target          externalName
	relativeBase    string
	packageOnly     bool
	child, relative bool
}

// resolveRelativePythonImport resolves a Python relative import (such as
// ".core", ".", or "...core") starting from filePath inside module. It returns
// the repo-relative base path, whether only __init__.py at that path is
// eligible (true when no submodule name follows the dots), and the logical
// dotted module name. Returns empty strings if the import leaves its top-level
// package.
func resolveRelativePythonImport(filePath, module, raw string) (basePath string, packageOnly bool, logicalModule string) {
	if !strings.HasPrefix(raw, ".") {
		return "", false, raw
	}
	pkg := module
	if path.Base(filePath) != "__init__.py" {
		pkg = ""
		if i := strings.LastIndex(module, "."); i >= 0 {
			pkg = module[:i]
		}
	}
	rest := strings.TrimLeft(raw, ".")
	up := len(raw) - len(rest) - 1
	parts := strings.Split(pkg, ".")
	if pkg == "" || up >= len(parts) {
		// A relative import cannot leave its top-level package.
		return "", false, ""
	}
	dir := path.Dir(filePath)
	if dir == "." || dir == "/" {
		return "", false, ""
	}
	for range up {
		dir = path.Dir(dir)
		if dir == "." || dir == "/" {
			return "", false, ""
		}
	}
	logical := strings.Trim(strings.Join(parts[:len(parts)-up], ".")+"."+rest, ".")
	if rest == "" {
		return dir, true, logical
	}
	return dir + "/" + strings.ReplaceAll(rest, ".", "/"), false, logical
}

// pythonModulePaths returns the exact repo paths that can define a Python
// module at basePath.
func pythonModulePaths(basePath string, packageOnly bool) []string {
	if basePath == "" {
		return nil
	}
	if packageOnly {
		return []string{basePath + "/__init__.py"}
	}
	return []string{basePath + ".py", basePath + "/__init__.py"}
}

// A canonical dotted name never authorizes a filesystem lookup. Both
// paths use the current admitted inventory, rejecting namespace packages,
// missing ancestors and file/package collisions.
func (p pythonExternal) eligible(caller string, find func(string) pythonModule, findPath func(string) (pythonModule, pathState)) bool {
	if !p.child {
		return true
	}
	if p.relativeBase != "" && findPath != nil {
		if relativePythonModuleState(p.relativeBase, false, findPath) == pythonUnknown {
			return false
		}
		depth := strings.Count(p.target.module, ".")
		return relativePackageChain(p.relativeBase, depth, true, findPath)
	}
	if find(p.target.module) == pythonUnknown {
		return false
	}
	if p.relative && !packageChain(caller, false, find) {
		return false
	}
	return packageChain(p.target.module, true, find)
}

func relativePythonModuleState(basePath string, packageOnly bool, findPath func(string) (pythonModule, pathState)) pythonModule {
	matched, complete := resolvePathOrigins(pythonModulePaths(basePath, packageOnly), false, findPath)
	if !complete || len(matched) != 1 {
		return pythonUnknown
	}
	return matched[0]
}

func relativePackageChain(basePath string, depth int, requireInert bool, findPath func(string) (pythonModule, pathState)) bool {
	dir := basePath
	for range depth {
		dir = path.Dir(dir)
		if dir == "." || dir == "/" {
			return false
		}
		kind, state := findPath(dir + "/__init__.py")
		if state != pathUsable || (kind != pythonInert && (requireInert || kind != pythonPackage)) {
			return false
		}
		requireInert = false
	}
	return !requireInert
}

func packageChain(module string, requireInert bool, find func(string) pythonModule) bool {
	for range MaxCandidates {
		end := strings.LastIndexByte(module, '.')
		if end < 0 {
			return !requireInert
		}
		module = module[:end]
		kind := find(module)
		if kind != pythonInert && (requireInert || kind != pythonPackage) {
			return false
		}
		requireInert = false
	}
	return false
}

func (a *analysis) pythonModule(module string) pythonModule {
	origins, complete := a.moduleOrigins("python", module)
	if len(origins) != 1 || !complete || a.writes[module] {
		return pythonUnknown
	}
	return origins[0].doc.py
}

func (a *analysis) lookupPythonModuleByPath(filePath string) (pythonModule, pathState) {
	if a.incomplete {
		return pythonUnknown, pathUnusable
	}
	d, state := a.lookupPath(filePath)
	if state != pathUsable {
		return pythonUnknown, state
	}
	if d.py == pythonUnknown || a.writes[d.module] {
		return pythonUnknown, pathUnusable
	}
	return d.py, pathUsable
}

func (v *moduleView) pythonModule(module string) pythonModule {
	if m := v.modules[module]; m != nil && !v.writes[module] {
		return m.py
	}
	return pythonUnknown
}

func (v *moduleView) lookupPythonModuleByPath(filePath string) (pythonModule, pathState) {
	m, state := v.lookupPath(filePath)
	if state != pathUsable {
		return pythonUnknown, state
	}
	if m.py == pythonUnknown || v.writes[m.module] {
		return pythonUnknown, pathUnusable
	}
	return m.py, pathUsable
}

// Look up the exported declaration separately from the proof that the
// imported receiver denotes a child module. Both projections require a
// direct, unconditional function definition at the module root.
func childFunction(n Node, kind string) bool {
	return n.Parent == 0 && n.Kind == "function_definition" && kind == "function"
}

func (d *document) lookupChild(imp imported, i int, suffix string, deferred *pythonExternal) ([]binding, string) {
	child, valid := d.fromChild(imp, i, suffix)
	if !valid {
		return nil, "dynamic_receiver"
	}
	if deferred != nil {
		*deferred = child
		return nil, "import_binding"
	}
	if !child.eligible(d.module, d.analysis.pythonModule, d.analysis.lookupPythonModuleByPath) {
		return nil, "unproven_submodule"
	}
	var origins []binding
	var complete bool
	if child.relativeBase != "" {
		origins, complete = d.analysis.pathOrigins(pythonModulePaths(child.relativeBase, false))
	} else {
		origins, complete = d.analysis.moduleOrigins("python", child.target.module)
	}
	if len(origins) != 1 || !complete {
		return nil, "unproven_submodule"
	}
	origin := origins[0].doc
	opts := origin.symbols[symbol{0, suffix}]
	if len(opts) != 1 || !opts[0].exported() || !childFunction(origin.unit.nodes[opts[0].index], opts[0].kind) {
		return nil, "unproven_submodule"
	}
	return opts, "import_binding"
}

func (d *document) fromChild(imp imported, i int, suffix string) (pythonExternal, bool) {
	u := d.unit
	if u.file.Lang != "python" || d.py == pythonUnknown || imp.invalid || imp.node >= i || strings.Contains(imp.name, ".") || strings.Contains(suffix, ".") || suffix == "" {
		return pythonExternal{}, false
	}
	stmt := u.nodes[imp.node].Parent
	if stmt <= 0 || u.nodes[stmt].Kind != "import_from_statement" || u.nodes[stmt].Parent != 0 {
		return pythonExternal{}, false
	}
	rel := strings.HasPrefix(u.name(u.field(stmt, "module_name")), ".")
	if rel && path.Dir(u.file.Path) == "." {
		return pythonExternal{}, false
	}
	target := externalName{imp.module + "." + imp.name, suffix}
	childBase := ""
	if imp.relativeBase != "" {
		childBase = imp.relativeBase + "/" + imp.name
	}
	return pythonExternal{target: target, relativeBase: childBase, child: true, relative: rel}, true
}

// Cover Python targets beyond plain assignments and parameters. A receiver
// write can replace the selected member even when the alias is never assigned.
func (d *document) pythonWrite(i int) {
	u := d.unit
	n := u.nodes[i]
	if d.enclosing[i] == 0 && d.definitions[i].name == "__getattr__" {
		d.py = pythonUnknown
	}
	if n.Kind != "identifier" || n.Parent < 0 {
		return
	}
	name := u.name(i)
	if d.enclosing[i] == 0 && has("__path__ __getattr__ globals exec", name) {
		d.py = pythonUnknown
	}
	if u.mutatorArgument(i) || u.nodes[n.Parent].Kind == "attribute" && u.pythonTarget(i) {
		if d.receivers == nil {
			d.receivers = map[string]bool{}
		}
		d.receivers[name] = true
		return
	}
	if !u.pythonTarget(i) {
		return
	}
	k := symbol{d.enclosing[i], name}
	if len(d.masks[k]) > 0 {
		return
	}
	if d.pyWrites == nil {
		d.pyWrites = map[symbol]bool{}
	}
	d.pyWrites[k] = true
}

// These are possible writes, not unconditional value-flow edges.
func (u *unit) pythonTarget(i int) bool {
	child := i
	for range MaxCandidates {
		p := u.nodes[child].Parent
		if p < 0 {
			return false
		}
		field := u.nodes[child].Field
		switch u.nodes[p].Kind {
		case "tuple_pattern", "list_pattern", "pattern_list", "list_splat_pattern", "dictionary_splat_pattern", "parenthesized_expression", "expression_list", "dotted_name":
			child = p
			continue
		case "attribute":
			if field != "object" {
				return false
			}
			child = p
			continue
		case "assignment", "for_statement", "for_in_clause", "augmented_assignment":
			if field != "left" {
				return false
			}
		case "typed_parameter", "typed_default_parameter":
			if u.first[p] != child {
				return false
			}
		case "named_expression":
			if field != "name" {
				return false
			}
		case "as_pattern":
			if field != "alias" {
				return false
			}
		case "as_pattern_target", "case_pattern", "delete_statement", "nonlocal_statement", "global_statement", "lambda_parameters", "parameters":
		default:
			return false
		}
		return true
	}
	return true
}

// A sibling function or another file can replace a module member. Keep
// only the explicit imported receiver identities, never mutated values or
// tree references. Rebind these facts when constructing each snapshot.
type pythonMutations map[string]bool

func (p *pythonMutations) include(modules []string) {
	for _, name := range modules {
		if *p == nil {
			*p = pythonMutations{}
		}
		(*p)[name] = true
	}
}

func (u *unit) mutatorArgument(i int) bool {
	p := u.nodes[i].Parent
	if u.nodes[p].Kind != "argument_list" || u.first[p] != i {
		return false
	}
	call := u.nodes[p].Parent
	return call >= 0 && has("setattr delattr builtins.setattr builtins.delattr", u.name(u.field(call, "function")))
}

func (d *document) modifiedModules() []string {
	if len(d.receivers) == 0 {
		return nil
	}
	var names []string
	for k, imp := range d.imports {
		if !d.receivers[k.name] || imp.module == "" {
			continue
		}
		name := strings.Clone(imp.module)
		if imp.name != "" {
			name += "." + imp.name
		}
		names = append(names, name)
	}
	return names
}

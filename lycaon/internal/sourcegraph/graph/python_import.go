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
	child, relative bool
}

// A canonical dotted name never authorizes a filesystem lookup. Both
// paths use the current admitted inventory, rejecting namespace packages,
// missing ancestors and file/package collisions.
func (p pythonExternal) eligible(caller string, find func(string) pythonModule) bool {
	if !p.child {
		return true
	}
	if find(p.target.module) == pythonUnknown {
		return false
	}
	if p.relative && !packageChain(caller, false, find) {
		return false
	}
	return packageChain(p.target.module, true, find)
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

func (v *moduleView) pythonModule(module string) pythonModule {
	if m := v.modules[module]; m != nil && !v.writes[module] {
		return m.py
	}
	return pythonUnknown
}

// Look up the exported declaration separately from the proof that the
// imported receiver denotes a child module. Both projections require a
// direct, unconditional function definition at the module root.
func childFunction(n Node, kind string) bool {
	return n.Parent == 0 && n.Kind == "function_definition" && kind == "function"
}

func (d *document) lookupChild(imp imported, i int, suffix string, deferred *pythonExternal) ([]decl, string) {
	child, valid := d.fromChild(imp, i, suffix)
	if !valid {
		return nil, "dynamic_receiver"
	}
	if deferred != nil {
		*deferred = child
		return nil, "import_binding"
	}
	var leftOut bool
	var leftOutSet string
	find := func(mod string) pythonModule {
		kind, cert, set := d.analysis.origins.pythonModuleKind(mod)
		if cert == uncertainLeftOut {
			leftOut = true
			leftOutSet = set
		}
		return kind
	}
	if !child.eligible(d.module, find) {
		if leftOut {
			d.analysis.noteLeftOut("python", leftOutSet)
			return nil, "origin_left_out"
		}
		return nil, "unproven_submodule"
	}
	mods, cert, set := d.analysis.origins.moduleOrigins("python", child.target.module)
	if cert == uncertainLeftOut {
		d.analysis.noteLeftOut("python", set)
		return nil, "origin_left_out"
	}
	if cert != certain || len(mods) != 1 {
		return nil, "unproven_submodule"
	}
	opts := d.analysis.origins.originDecls(mods[0], suffix)
	if len(opts) != 1 || !opts[0].exported || !opts[0].direct {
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
	return pythonExternal{target: target, child: true, relative: rel}, true
}

// Cover Python targets beyond plain assignments and parameters. A receiver
// write can replace the selected member even when the alias is never assigned.
func (d *document) pythonWrite(i int) {
	u := d.unit
	n := u.nodes[i]
	if d.owner[i] == 0 && d.definitions[i].name == "__getattr__" {
		d.py = pythonUnknown
	}
	if n.Kind != "identifier" || n.Parent < 0 {
		return
	}
	name := u.name(i)
	if d.owner[i] == 0 && has("__path__ __getattr__ globals exec", name) {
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
	k := symbol{d.owner[i], name}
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

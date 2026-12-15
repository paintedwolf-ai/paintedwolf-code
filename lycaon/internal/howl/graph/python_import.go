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
		if u.nodes[i].Kind == "expression_statement" {
			j := u.first[i]
			if j != 0 && u.nodes[j].Kind == "string" && strings.IndexAny(u.raw(j), "\"'") == 0 {
				continue
			}
		}
		if !has("comment pass_statement", u.nodes[i].Kind) {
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

func (a *analysis) pythonModule(module string) pythonModule {
	if a.incomplete || a.missingModules[namespace{"python", module}] || len(a.modules[module]) > MaxCandidates {
		return pythonUnknown
	}
	found := pythonUnknown
	for _, d := range a.modules[module] {
		if d.unit.file.Lang != "python" {
			continue
		}
		if found != pythonUnknown || d.py == pythonUnknown {
			return pythonUnknown
		}
		found = d.py
	}
	return found
}
func (v *moduleView) pythonModule(module string) pythonModule {
	if m := v.modules[module]; m != nil {
		return m.py
	}
	return pythonUnknown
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

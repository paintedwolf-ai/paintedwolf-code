package graph

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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

func classifyPythonModule(u *unit) pythonModule {
	if u.file.Lang != "python" || !strings.HasSuffix(u.file.Path, ".py") ||
		strings.Contains(strings.TrimSuffix(u.file.Path, ".py"), ".") {
		return pythonUnknown
	}
	if !strings.HasSuffix(u.file.Path, "/__init__.py") {
		return pythonSource
	}
	if u.malformed {
		return pythonUnknown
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

// A canonical dotted name never authorizes a filesystem lookup. Both
// paths use the current admitted inventory, rejecting namespace packages,
// missing ancestors and file/package collisions.
func childEligible(caller, targetModule string, relative bool, find func(string) pythonModule) bool {
	if find(targetModule) == pythonUnknown {
		return false
	}
	if relative && !packageChain(caller, false, find) {
		return false
	}
	return packageChain(targetModule, true, find)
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

// Look up the exported declaration separately from the proof that the
// imported receiver denotes a child module. Both projections require a
// direct, unconditional function definition at the module root.
func childFunction(n Node, kind string) bool {
	return n.Parent == 0 && n.Kind == "function_definition" && kind == "function"
}

func lookupPythonChild(d *document, imp imported, i int, suffix string, c *callReference) ([]decl, relation.UnresolvedCallReason) {
	child, valid := fromPythonChild(d, imp, i, suffix)
	if !valid {
		return nil, relation.ReasonDynamicReceiver
	}
	c.deferred = child
	return nil, relation.ReasonImportBinding
}

func fromPythonChild(d *document, imp imported, i int, suffix string) (deferredRef, bool) {
	u := d.unit
	if u.file.Lang != "python" || d.py == pythonUnknown || imp.invalid || imp.node >= i || strings.Contains(imp.name, ".") || strings.Contains(suffix, ".") || suffix == "" {
		return deferredRef{}, false
	}
	stmt := u.nodes[imp.node].Parent
	if stmt <= 0 || u.nodes[stmt].Kind != "import_from_statement" || u.nodes[stmt].Parent != 0 {
		return deferredRef{}, false
	}
	rel := strings.HasPrefix(u.name(u.field(stmt, "module_name")), ".")
	if rel && path.Dir(u.file.Path) == "." {
		return deferredRef{}, false
	}
	return deferredRef{
		kind:     deferPythonChild,
		lang:     "python",
		module:   pythonMember(imp.module, imp.name),
		name:     suffix,
		relative: rel,
	}, true
}

// Cover Python targets beyond plain assignments and parameters. A receiver
// write can replace the selected member even when the alias is never assigned.
func pythonWrite(d *document, i int) {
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
	if mutatorArgument(u, i) || u.nodes[n.Parent].Kind == "attribute" && pythonTarget(u, i) {
		if d.receivers == nil {
			d.receivers = map[string]bool{}
		}
		d.receivers[name] = true
		return
	}
	if !pythonTarget(u, i) {
		return
	}
	k := symbol{d.scope[i], name}
	if len(d.links.masks[k]) > 0 {
		return
	}
	if d.pyWrites == nil {
		d.pyWrites = map[symbol]bool{}
	}
	d.pyWrites[k] = true
}

// These are possible writes, not unconditional value-flow edges.
func pythonTarget(u *unit, i int) bool {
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

func (p *pythonMutations) include(l sourceLayout, f File, modules []moduleRef) {
	for _, ref := range modules {
		name, ok := l.place(f, ref)
		if !ok {
			continue
		}
		if *p == nil {
			*p = pythonMutations{}
		}
		to := l.locate("python", f.Path, name)
		if to.place == placeHere {
			(*p)[to.name] = true
			if to.module != "" {
				(*p)[to.module] = true
			}
		}
	}
}

func mutatorArgument(u *unit, i int) bool {
	p := u.nodes[i].Parent
	if u.nodes[p].Kind != "argument_list" || u.first[p] != i {
		return false
	}
	call := u.nodes[p].Parent
	return call >= 0 && has("setattr delattr builtins.setattr builtins.delattr", u.name(u.field(call, "function")))
}

func modifiedModules(d *document) []moduleRef {
	if len(d.receivers) == 0 {
		return nil
	}
	var refs []moduleRef
	for k, imp := range d.links.imports {
		if d.receivers[k.name] && imp.module != "" {
			refs = append(refs, moduleRef{name: pythonMember(imp.module, imp.name)})
		}
	}
	return refs
}

func pythonMember(module, name string) string {
	if strings.HasSuffix(module, ".") {
		return module + name
	}
	return joinDots(module, name)
}

// Resolve the written dots after reading package markers. Two import roots
// can expose the same logical package, but only one contains this caller.
func (l sourceLayout) relativePython(from, written string) importTarget {
	root := l.pythonRoot(File{Path: from, Lang: "python"})
	dir := path.Dir(from)
	rest := strings.TrimLeft(written, ".")
	for range len(written) - len(rest) - 1 {
		dir = path.Dir(dir)
	}
	if dir == "." || root != "" && !strings.HasPrefix(dir, root+"/") {
		return importTarget{}
	}
	base := path.Join(dir, strings.ReplaceAll(rest, ".", "/"))
	logical := strings.TrimPrefix(base, root+"/")
	return importTarget{place: placeHere, name: "/" + base, module: strings.ReplaceAll(logical, "/", ".")}
}

package untypedboundary

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// oarFactsHaveEvaluatorTypes: every value written into a fact map that
// reaches the rule evaluator has a Go type the evaluator's fact coercion
// reads. The evaluator asserts exact types, so a named type (even one over
// string) makes every rule that reads the fact raise. The accepted types are
// the ones oarcore's coercion asserts; the fact boundary is every exported
// oarcore function taking a map[string]any, and every module function that
// passes its own map[string]any parameter to one of those.
func oarFactsHaveEvaluatorTypes(r *invariants.Run) {
	funcs := functions(r)
	core := r.TypedPackage("internal/oarcore")
	accepted := coercedTypes(r, funcs, core)
	sinks := map[*types.Func]bool{}
	for obj := range funcs {
		if obj.Pkg() == core.Types && obj.Exported() && factParam(obj) >= 0 {
			sinks[obj] = true
		}
	}
	r.Expect(len(sinks), "exported oarcore functions taking facts")
	for changed := true; changed; {
		changed = false
		for obj, site := range funcs {
			if sinks[obj] || factParam(obj) < 0 {
				continue
			}
			params := map[types.Object]bool{}
			sig := obj.Type().(*types.Signature)
			for i := range sig.Params().Len() {
				params[sig.Params().At(i)] = true
			}
			ast.Inspect(site.decl.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || sinks[obj] || !sinks[origin(site.calledFunction(call))] {
					return true
				}
				for _, arg := range call.Args {
					if params[paramObject(site.pkg, arg)] && factMap(site.pkg.Info.TypeOf(arg)) {
						sinks[obj] = true
						changed = true
					}
				}
				return true
			})
		}
	}

	c := &factCheck{r: r, funcs: funcs, accepted: accepted, producers: map[*types.Func]bool{}}
	for _, site := range funcs {
		ast.Inspect(site.decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !sinks[origin(site.calledFunction(call))] {
				return true
			}
			for _, arg := range call.Args {
				if factMap(site.pkg.Info.TypeOf(arg)) {
					c.flow(site, arg)
				}
			}
			return true
		})
	}
	r.Expect(c.maps, "fact maps reaching the rule evaluator")
}

// factParam returns the index of fn's first map[string]any parameter, or -1.
func factParam(fn *types.Func) int {
	params := fn.Type().(*types.Signature).Params()
	for i := range params.Len() {
		if factMap(params.At(i).Type()) {
			return i
		}
	}
	return -1
}

// factMap reports map[string]any.
func factMap(t types.Type) bool {
	if t == nil {
		return false
	}
	m, ok := t.Underlying().(*types.Map)
	if !ok || !isAny(m.Elem()) {
		return false
	}
	key, ok := m.Key().(*types.Basic)
	return ok && key.Kind() == types.String
}

// coercedTypes returns the types oarcore's fact coercion asserts, read from
// the type assertions and type-switch cases of coerce and the oarcore
// functions it calls.
func coercedTypes(r *invariants.Run, funcs map[*types.Func]funcSite, core *invariants.TypedPackage) []types.Type {
	coerce, ok := core.Types.Scope().Lookup("coerce").(*types.Func)
	if !ok {
		r.Fatalf("oarcore.coerce is not a function")
	}
	var out []types.Type
	seen := map[*types.Func]bool{}
	var walk func(fn *types.Func)
	walk = func(fn *types.Func) {
		site, ok := funcs[fn]
		if !ok || seen[fn] {
			return
		}
		seen[fn] = true
		ast.Inspect(site.decl.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeAssertExpr:
				if n.Type != nil {
					out = append(out, core.Info.TypeOf(n.Type))
				}
			case *ast.CaseClause:
				if sw := enclosingTypeSwitch(site.decl.Body, n); sw {
					for _, expr := range n.List {
						if t := core.Info.TypeOf(expr); t != nil && !isNil(t) {
							out = append(out, t)
						}
					}
				}
			case *ast.CallExpr:
				if callee := site.calledFunction(n); callee != nil && callee.Pkg() == core.Types {
					walk(callee)
				}
			}
			return true
		})
	}
	walk(coerce)
	r.Expect(len(out), "types oarcore.coerce asserts")
	return out
}

// enclosingTypeSwitch reports whether clause belongs to a type switch.
func enclosingTypeSwitch(body *ast.BlockStmt, clause *ast.CaseClause) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if sw, ok := n.(*ast.TypeSwitchStmt); ok {
			for _, stmt := range sw.Body.List {
				if stmt == clause {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

func isNil(t types.Type) bool {
	b, ok := t.(*types.Basic)
	return ok && b.Kind() == types.UntypedNil
}

// factCheck follows fact maps from the evaluator boundary back to where
// their entries are written.
type factCheck struct {
	r         *invariants.Run
	funcs     map[*types.Func]funcSite
	accepted  []types.Type
	producers map[*types.Func]bool
	maps      int
}

// flow checks the map expr evaluates to within site.
func (c *factCheck) flow(site funcSite, expr ast.Expr) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CompositeLit:
		c.literal(site, e)
	case *ast.CallExpr:
		c.producer(site.calledFunction(e))
	case *ast.Ident:
		obj := site.pkg.Info.Uses[e]
		if obj == nil {
			return
		}
		c.variable(site, obj)
	}
}

// producer checks every map a module function returns.
func (c *factCheck) producer(fn *types.Func) {
	fn = origin(fn)
	site, ok := c.funcs[fn]
	if !ok || c.producers[fn] {
		return
	}
	c.producers[fn] = true
	ast.Inspect(site.decl.Body, func(n ast.Node) bool {
		if _, nested := n.(*ast.FuncLit); nested {
			return false
		}
		if ret, ok := n.(*ast.ReturnStmt); ok {
			for _, result := range ret.Results {
				if factMap(site.pkg.Info.TypeOf(result)) {
					c.flow(site, result)
				}
			}
		}
		return true
	})
}

// variable checks every assignment to obj and every entry written into it
// within site.
func (c *factCheck) variable(site funcSite, obj types.Object) {
	ast.Inspect(site.decl.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				if index, ok := lhs.(*ast.IndexExpr); ok && paramObject(site.pkg, index.X) == obj {
					if len(s.Lhs) == len(s.Rhs) {
						c.value(site, s.Rhs[i])
					} else if tuple, ok := site.pkg.Info.TypeOf(s.Rhs[0]).(*types.Tuple); ok {
						c.typed(site.file, lhs.Pos(), tuple.At(i).Type())
					}
					continue
				}
				id, ok := lhs.(*ast.Ident)
				if !ok || len(s.Lhs) != len(s.Rhs) {
					continue
				}
				if site.pkg.Info.Defs[id] == obj || site.pkg.Info.Uses[id] == obj {
					c.flow(site, s.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i, name := range s.Names {
				if site.pkg.Info.Defs[name] == obj && i < len(s.Values) {
					c.flow(site, s.Values[i])
				}
			}
		}
		return true
	})
}

// literal checks each value of a map literal.
func (c *factCheck) literal(site funcSite, lit *ast.CompositeLit) {
	if !factMap(site.pkg.Info.TypeOf(lit)) {
		return
	}
	c.maps++
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			c.value(site, kv.Value)
		}
	}
}

// value checks one fact value: nested map literals are checked entry by
// entry; anything else must have a type the coercion asserts.
func (c *factCheck) value(site funcSite, expr ast.Expr) {
	if lit, ok := ast.Unparen(expr).(*ast.CompositeLit); ok && factMap(site.pkg.Info.TypeOf(lit)) {
		c.literal(site, lit)
		return
	}
	c.typed(site.file, expr.Pos(), site.pkg.Info.Types[expr].Type)
}

// typed checks one fact value's type.
func (c *factCheck) typed(file *invariants.GoFile, pos token.Pos, t types.Type) {
	if t == nil || types.IsInterface(t) || isNil(t) {
		return
	}
	if b, ok := t.(*types.Basic); ok && b.Info()&types.IsUntyped != 0 {
		t = types.Default(t)
	}
	for _, want := range c.accepted {
		if types.Identical(t, want) {
			return
		}
	}
	c.r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: file.Site(pos)}, "fact value of type %s is not a type the rule evaluator reads; convert it (for example with String()) where the fact is written", t)
}

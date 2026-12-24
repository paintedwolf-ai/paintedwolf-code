package specsync

import (
	"go/ast"
	"go/types"
)

// A validator can expose a sentinel only for selected receiver variants.
type receiverGuard struct {
	field  *types.Var
	values map[string]bool
	owner  types.Type
}

func receiverGuards(decls map[*types.Func]funcDeclInfo, sums map[*types.Func]*errorFlow, producers map[*types.Func]bool, sentinel *types.Var) map[*types.Func]*receiverGuard {
	guards := map[*types.Func]*receiverGuard{}
	for fn := range producers {
		sig := fn.Type().(*types.Signature)
		if sig.Recv() == nil || sig.Params().Len() != 0 || sig.Results().Len() != 1 || sums[fn].direct[sentinel] {
			continue
		}
		di := decls[fn]
		for _, stmt := range di.decl.Body.List {
			sw, ok := stmt.(*ast.SwitchStmt)
			if !ok {
				continue
			}
			sel, ok := sw.Tag.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok || di.info.Uses[id] != sig.Recv() {
				continue
			}
			field, ok := di.info.Uses[sel.Sel].(*types.Var)
			if !ok {
				continue
			}
			values := sentinelCases(di, sw, sums[fn], producers)
			if len(values) > 0 {
				guards[fn] = &receiverGuard{owner: sig.Recv().Type(), field: field, values: values}
			}
		}
	}
	return guards
}

// Every producing edge must be confined to an explicit constant case.
func sentinelCases(di funcDeclInfo, sw *ast.SwitchStmt, sum *errorFlow, producers map[*types.Func]bool) map[string]bool {
	values := map[string]bool{}
	valid := true
	ast.Inspect(di.decl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn := calledFuncObj(call.Fun, di.info)
		if !sum.callees[fn] || !producers[fn] {
			return true
		}
		for _, stmt := range sw.Body.List {
			c := stmt.(*ast.CaseClause)
			if call.Pos() < c.Pos() || call.End() > c.End() || len(c.List) == 0 {
				continue
			}
			for _, label := range c.List {
				v := di.info.Types[label].Value
				if v == nil {
					valid = false
					return false
				}
				values[v.ExactString()] = true
			}
			return true
		}
		valid = false
		return false
	})
	if !valid {
		return nil
	}
	return values
}

// Propagate a conditional return through wrappers until a caller selects a variant.
func sentinelClosure(sums map[*types.Func]*errorFlow, sentinel *types.Var, guards map[*types.Func]*receiverGuard, decls map[*types.Func]funcDeclInfo) map[*types.Func]bool {
	producers := map[*types.Func]bool{}
	for fn, sum := range sums {
		if sum.direct[sentinel] {
			producers[fn] = true
		}
	}
	conditional := map[*types.Func]map[*receiverGuard]bool{}
	for fn, g := range guards {
		conditional[fn] = map[*receiverGuard]bool{g: true}
	}
	type edge struct {
		fn, callee *types.Func
		guard      *receiverGuard
	}
	visited := map[edge]bool{}
	for changed := true; changed; {
		changed = false
		for fn, sum := range sums {
			if producers[fn] || guards[fn] != nil {
				continue
			}
			for callee := range sum.callees {
				if producers[callee] {
					producers[fn] = true
					changed = true
					break
				}
				for g := range conditional[callee] {
					key := edge{fn, callee, g}
					if visited[key] {
						continue
					}
					visited[key] = true
					switch g.selectedAt(decls[fn], callee, decls) {
					case bypassesGuard:
						continue
					case selectsGuard:
						producers[fn] = true
						changed = true
					case forwardsGuard:
						if conditional[fn] == nil {
							conditional[fn] = map[*receiverGuard]bool{}
						}
						conditional[fn][g] = true
						changed = true
					}
				}
			}
		}
	}
	return producers
}

type guardSelection int

const (
	bypassesGuard guardSelection = iota
	forwardsGuard
	selectsGuard
)

func (g *receiverGuard) selectedAt(di funcDeclInfo, callee *types.Func, decls map[*types.Func]funcDeclInfo) guardSelection {
	selected := bypassesGuard
	ast.Inspect(di.decl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || calledFuncObj(call.Fun, di.info) != callee {
			return true
		}
		selected = max(selected, g.selection(call, di, decls, map[ast.Node]bool{}, nil))
		return selected != selectsGuard
	})
	return selected
}

// Follow the returned value of each constructor and local values feeding a call.
func (g *receiverGuard) selection(n ast.Node, di funcDeclInfo, decls map[*types.Func]funcDeclInfo, seen map[ast.Node]bool, bindings map[types.Object]string) guardSelection {
	if seen[n] {
		return forwardsGuard
	}
	seen[n] = true
	defer delete(seen, n)
	selected := forwardsGuard
	ast.Inspect(n, func(child ast.Node) bool {
		if selected == selectsGuard {
			return false
		}
		switch v := child.(type) {
		case *ast.CompositeLit:
			if types.Identical(di.info.TypeOf(v), g.owner) {
				selected = g.literalSelection(v, di.info, bindings)
				return false
			}
		case *ast.Ident:
			obj, ok := di.info.Uses[v].(*types.Var)
			if !ok || obj.IsField() {
				return true
			}
			switch obj.Type().Underlying().(type) {
			case *types.Struct, *types.Pointer:
			default:
				return true
			}
			for _, value := range assignedValues(di, obj) {
				if choice := g.selection(value, di, decls, seen, bindings); choice != forwardsGuard {
					selected = maxChoice(selected, choice)
				}
			}
		case *ast.CallExpr:
			if !types.Identical(di.info.TypeOf(v), g.owner) {
				return true
			}
			fn := calledFuncObj(v.Fun, di.info)
			if ctor, ok := decls[fn]; ok {
				params := fn.Type().(*types.Signature).Params()
				args := map[types.Object]string{}
				for i, arg := range v.Args {
					if i >= params.Len() {
						break
					}
					if value := di.info.Types[arg].Value; value != nil {
						args[params.At(i)] = value.ExactString()
					}
				}
				ast.Inspect(ctor.decl.Body, func(node ast.Node) bool {
					switch ret := node.(type) {
					case *ast.FuncLit:
						return false
					case *ast.ReturnStmt:
						for _, result := range ret.Results {
							selected = maxChoice(selected, g.selection(result, ctor, decls, seen, args))
						}
					}
					return selected != selectsGuard
				})
			}
		}
		return selected != selectsGuard
	})
	return selected
}

func maxChoice(a, b guardSelection) guardSelection {
	if a == forwardsGuard {
		return b
	}
	if b == forwardsGuard {
		return a
	}
	return max(a, b)
}

func (g *receiverGuard) literalSelection(lit *ast.CompositeLit, info *types.Info, bindings map[types.Object]string) guardSelection {
	fields, ok := g.owner.Underlying().(*types.Struct)
	if !ok {
		return forwardsGuard
	}
	for i, expr := range lit.Elts {
		if kv, ok := expr.(*ast.KeyValueExpr); ok {
			key, ok := kv.Key.(*ast.Ident)
			if !ok || info.Uses[key] != g.field {
				continue
			}
			expr = kv.Value
		} else if i >= fields.NumFields() || fields.Field(i) != g.field {
			continue
		}
		var label string
		if value := info.Types[expr].Value; value != nil {
			label = value.ExactString()
		} else if id, ok := expr.(*ast.Ident); ok {
			label = bindings[info.Uses[id]]
		}
		if label == "" || g.values[label] {
			return selectsGuard
		}
		return bypassesGuard
	}
	return forwardsGuard
}

func assignedValues(di funcDeclInfo, obj *types.Var) []ast.Expr {
	var values []ast.Expr
	ast.Inspect(di.decl.Body, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && i < len(stmt.Rhs) && resolvedVar(id, di.info) == obj {
					values = append(values, stmt.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i, id := range stmt.Names {
				if i < len(stmt.Values) && di.info.Defs[id] == obj {
					values = append(values, stmt.Values[i])
				}
			}
		}
		return true
	})
	return values
}

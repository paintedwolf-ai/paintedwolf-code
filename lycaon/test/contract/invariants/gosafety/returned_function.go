package gosafety

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// returnedFunctionNeverCallsItsResult checks that no function returns, in the
// slot of a named result of function type, a closure that calls that same
// named result. Returning such a closure overwrites the named result variable
// with the closure itself, causing unbounded self-recursion on invocation.
func returnedFunctionNeverCallsItsResult(r *invariants.Run) {
	checked := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for _, file := range pkg.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				switch fn := n.(type) {
				case *ast.FuncDecl:
					if fn.Body != nil {
						checked++
						checkFuncResults(r, pkg, fn.Type, fn.Body)
					}
				case *ast.FuncLit:
					if fn.Body != nil {
						checked++
						checkFuncResults(r, pkg, fn.Type, fn.Body)
					}
				}
				return true
			})
		}
	}
	r.Expect(checked, "functions inspected")
}

type namedFuncResult struct {
	slot int
	obj  *types.Var
}

func checkFuncResults(r *invariants.Run, pkg *invariants.TypedPackage, ft *ast.FuncType, body *ast.BlockStmt) {
	if ft == nil || ft.Results == nil {
		return
	}
	var results []namedFuncResult
	slot := 0
	for _, field := range ft.Results.List {
		if len(field.Names) == 0 {
			slot++
			continue
		}
		for _, name := range field.Names {
			if obj, ok := pkg.Info.Defs[name].(*types.Var); ok && name.Name != "_" {
				if _, isSig := obj.Type().Underlying().(*types.Signature); isSig {
					results = append(results, namedFuncResult{slot: slot, obj: obj})
				}
			}
			slot++
		}
	}
	if len(results) == 0 {
		return
	}

	lits, aliases := collectFuncBindings(pkg, body)

	// Walk only statements belonging to this function (do not descend into nested FuncLits).
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isNested := n.(*ast.FuncLit); isNested {
			return false
		}
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		if len(ret.Results) == 0 {
			// Naked return: check if any named function result was bound to a
			// closure that calls that same named result.
			for _, res := range results {
				if closureCallsResult(pkg, resolveObjectLits(res.obj, lits, aliases), res.obj) {
					r.ReportAt(ret.Pos(), "named function result %q returns a closure that calls %q", res.obj.Name(), res.obj.Name())
				}
			}
			return true
		}
		for _, res := range results {
			if res.slot >= len(ret.Results) {
				continue
			}
			exprLits := resolveExprLits(pkg, ret.Results[res.slot], lits, aliases)
			if closureCallsResult(pkg, exprLits, res.obj) {
				r.ReportAt(ret.Results[res.slot].Pos(), "return in named function result %q yields a closure that calls %q", res.obj.Name(), res.obj.Name())
			}
		}
		return true
	})
}

func collectFuncBindings(pkg *invariants.TypedPackage, body *ast.BlockStmt) (map[types.Object][]*ast.FuncLit, map[types.Object][]types.Object) {
	lits := map[types.Object][]*ast.FuncLit{}
	aliases := map[types.Object][]types.Object{}

	record := func(lhs ast.Expr, rhs ast.Expr) {
		lhsID, ok := unparen(lhs).(*ast.Ident)
		if !ok || lhsID.Name == "_" {
			return
		}
		lhsObj := pkg.Info.ObjectOf(lhsID)
		if lhsObj == nil {
			return
		}
		switch val := unparen(rhs).(type) {
		case *ast.FuncLit:
			lits[lhsObj] = append(lits[lhsObj], val)
		case *ast.Ident:
			if rhsObj := pkg.Info.ObjectOf(val); rhsObj != nil && rhsObj != lhsObj {
				aliases[lhsObj] = append(aliases[lhsObj], rhsObj)
			}
		}
	}

	ast.Inspect(body, func(n ast.Node) bool {
		if _, isNested := n.(*ast.FuncLit); isNested {
			return false
		}
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == len(s.Rhs) {
				for i := range s.Lhs {
					record(s.Lhs[i], s.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			if len(s.Names) == len(s.Values) {
				for i := range s.Names {
					record(s.Names[i], s.Values[i])
				}
			}
		}
		return true
	})
	return lits, aliases
}

func resolveExprLits(pkg *invariants.TypedPackage, expr ast.Expr, lits map[types.Object][]*ast.FuncLit, aliases map[types.Object][]types.Object) []*ast.FuncLit {
	switch e := unparen(expr).(type) {
	case *ast.FuncLit:
		return []*ast.FuncLit{e}
	case *ast.Ident:
		obj := pkg.Info.ObjectOf(e)
		if obj == nil {
			return nil
		}
		return resolveObjectLits(obj, lits, aliases)
	default:
		return nil
	}
}

func resolveObjectLits(start types.Object, lits map[types.Object][]*ast.FuncLit, aliases map[types.Object][]types.Object) []*ast.FuncLit {
	var out []*ast.FuncLit
	seen := map[types.Object]bool{}
	queue := []types.Object{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		out = append(out, lits[cur]...)
		queue = append(queue, aliases[cur]...)
	}
	return out
}

func closureCallsResult(pkg *invariants.TypedPackage, candidates []*ast.FuncLit, resultObj *types.Var) bool {
	for _, lit := range candidates {
		if lit == nil || lit.Body == nil {
			continue
		}
		if bodyCallsObject(pkg, lit.Body, resultObj) {
			return true
		}
	}
	return false
}

func bodyCallsObject(pkg *invariants.TypedPackage, body *ast.BlockStmt, target *types.Var) bool {
	tainted := map[types.Object]bool{target: true}
	// Collect local aliases of target inside the closure body.
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == len(s.Rhs) {
				for i := range s.Lhs {
					propagateAlias(pkg, s.Lhs[i], s.Rhs[i], tainted)
				}
			}
		case *ast.ValueSpec:
			if len(s.Names) == len(s.Values) {
				for i := range s.Names {
					propagateAlias(pkg, s.Names[i], s.Values[i], tainted)
				}
			}
		}
		return true
	})

	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := unparen(call.Fun).(*ast.Ident); ok {
			if obj := pkg.Info.Uses[id]; obj != nil && tainted[obj] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func propagateAlias(pkg *invariants.TypedPackage, lhs, rhs ast.Expr, tainted map[types.Object]bool) {
	rhsID, ok := unparen(rhs).(*ast.Ident)
	if !ok {
		return
	}
	rhsObj := pkg.Info.Uses[rhsID]
	if rhsObj == nil || !tainted[rhsObj] {
		return
	}
	lhsID, ok := unparen(lhs).(*ast.Ident)
	if !ok || lhsID.Name == "_" {
		return
	}
	if lhsObj := pkg.Info.ObjectOf(lhsID); lhsObj != nil {
		tainted[lhsObj] = true
	}
}

func unparen(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

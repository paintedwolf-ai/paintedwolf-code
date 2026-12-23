package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

// Follow a local reader result into the first argument of a returned union
// or a helper that returns the union of every slice field.
func mergedCatalogReaders(pkg *invariants.TypedPackage, overlay *types.Package) map[*types.Func]bool {
	union := overlay.Scope().Lookup("Union")
	origins := make(map[types.Object]*types.Func)
	written := make(map[types.Object]bool)
	merges := make(map[*types.Func]bool)
	var returned []*ast.CallExpr
	for _, file := range pkg.Syntax() {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			owner, ok := pkg.Info.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}
			var results []ast.Expr
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch stmt := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.AssignStmt:
					for _, lhs := range stmt.Lhs {
						if obj := assignedRoot(pkg, lhs); obj != nil {
							written[obj] = true
						}
					}
					id, ok := stmt.Lhs[0].(*ast.Ident)
					if !ok || len(stmt.Rhs) != 1 {
						break
					}
					if call, ok := stmt.Rhs[0].(*ast.CallExpr); ok && pkg.Info.Defs[id] != nil {
						origins[pkg.Info.Defs[id]], _ = typeutil.Callee(pkg.Info, call).(*types.Func)
					}
				case *ast.ReturnStmt:
					if len(stmt.Results) == 0 {
						results = append(results, nil)
						break
					}
					result := ast.Unparen(stmt.Results[0])
					results = append(results, result)
					if call, ok := result.(*ast.CallExpr); ok && len(call.Args) > 0 {
						returned = append(returned, call)
					}
				}
				return true
			})
			params := owner.Signature().Params()
			if params.Len() > 0 && !written[params.At(0)] && len(results) == 1 {
				merges[owner] = returnsUnion(pkg, union, params.At(0), results[0])
			}
		}
	}
	readers := make(map[*types.Func]bool)
	for _, call := range returned {
		fn, _ := typeutil.Callee(pkg.Info, call).(*types.Func)
		if fn != union && !merges[fn] {
			continue
		}
		if id, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok {
			input := pkg.Info.Uses[id]
			if origin := origins[input]; origin != nil && !written[input] {
				readers[origin] = true
			}
		}
	}
	return readers
}

func assignedRoot(pkg *invariants.TypedPackage, lhs ast.Expr) types.Object {
	switch e := ast.Unparen(lhs).(type) {
	case *ast.Ident:
		return pkg.Info.Uses[e]
	case *ast.SelectorExpr:
		return assignedRoot(pkg, e.X)
	case *ast.IndexExpr:
		return assignedRoot(pkg, e.X)
	case *ast.StarExpr:
		return assignedRoot(pkg, e.X)
	}
	return nil
}

func returnsUnion(pkg *invariants.TypedPackage, union types.Object, base *types.Var, result ast.Expr) bool {
	if result == nil {
		return false
	}
	isUnion := func(expr ast.Expr, field *types.Var) bool {
		call, ok := ast.Unparen(expr).(*ast.CallExpr)
		if !ok || typeutil.Callee(pkg.Info, call) != union || len(call.Args) == 0 {
			return false
		}
		arg := ast.Unparen(call.Args[0])
		if field != nil {
			sel, ok := arg.(*ast.SelectorExpr)
			if !ok || pkg.Info.Uses[sel.Sel] != field {
				return false
			}
			arg = ast.Unparen(sel.X)
		}
		id, ok := arg.(*ast.Ident)
		return ok && pkg.Info.Uses[id] == base
	}
	lit, ok := result.(*ast.CompositeLit)
	if !ok {
		return isUnion(result, nil)
	}
	record, ok := base.Type().Underlying().(*types.Struct)
	if !ok || !types.Identical(base.Type(), pkg.Info.TypeOf(lit)) {
		return false
	}
	fields := make(map[*types.Var]bool)
	for field := range record.Fields() {
		if _, ok := field.Type().Underlying().(*types.Slice); ok {
			fields[field] = true
		}
	}
	if len(fields) == 0 {
		return false
	}
	for _, elt := range lit.Elts {
		item, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return false
		}
		key, ok := item.Key.(*ast.Ident)
		if !ok {
			return false
		}
		field, _ := pkg.Info.Uses[key].(*types.Var)
		if fields[field] && isUnion(item.Value, field) {
			delete(fields, field)
		}
	}
	return len(fields) == 0
}

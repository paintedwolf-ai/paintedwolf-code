package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// A returned union preserves its first input. Follow that value through a
// field selection and a local merge helper to its catalog reader.
func mergedCatalogReaders(pkg *invariants.TypedPackage, overlay *types.Package) map[*types.Func]bool {
	readers := make(map[*types.Func]bool)
	union := overlay.Scope().Lookup("Union")
	merges := make(map[*types.Func]bool)
	origins := make(map[types.Object]*types.Func)
	written := make(map[types.Object]bool)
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
			params := owner.Signature().Params()
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch stmt := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.AssignStmt:
					for _, lhs := range stmt.Lhs {
						if id, ok := lhs.(*ast.Ident); ok && pkg.Info.Uses[id] != nil {
							written[pkg.Info.Uses[id]] = true
						}
					}
					id, ok := stmt.Lhs[0].(*ast.Ident)
					if !ok || len(stmt.Rhs) != 1 {
						break
					}
					if call, ok := stmt.Rhs[0].(*ast.CallExpr); ok && pkg.Info.Defs[id] != nil {
						origins[pkg.Info.Defs[id]] = pkg.Callee(call)
					}
				case *ast.ReturnStmt:
					for _, expr := range stmt.Results {
						ast.Inspect(expr, func(node ast.Node) bool {
							call, ok := node.(*ast.CallExpr)
							if !ok {
								return true
							}
							returned = append(returned, call)
							if pkg.Callee(call) == union && params.Len() > 0 &&
								firstInput(pkg, call) == params.At(0) {
								merges[owner] = true
							}
							return false
						})
					}
				}
				return true
			})
		}
	}
	for _, call := range returned {
		fn := pkg.Callee(call)
		if fn == union || merges[fn] {
			input := firstInput(pkg, call)
			if origin := origins[input]; origin != nil && !written[input] {
				readers[origin] = true
			}
		}
	}
	return readers
}

func firstInput(pkg *invariants.TypedPackage, call *ast.CallExpr) types.Object {
	if len(call.Args) == 0 {
		return nil
	}
	arg := ast.Unparen(call.Args[0])
	if field, ok := arg.(*ast.SelectorExpr); ok {
		arg = ast.Unparen(field.X)
	}
	if id, ok := arg.(*ast.Ident); ok {
		return pkg.Info.Uses[id]
	}
	return nil
}

package analyzers

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const ownModulePrefix = "github.com/lycaon/lycaon/"

var allowedCleanupMethods = map[string]bool{
	"Close":          true,
	"CloseWithError": true,
	"CloseRead":      true,
	"CloseWrite":     true,
	"Stop":           true,
	"Rollback":       true,
	"Release":        true,
	"Cleanup":        true,
	"Unlock":         true,
}

// DiscardedErr reports blank assignments that discard the trailing error
// returned by a call into our own module.
var DiscardedErr = &analysis.Analyzer{
	Name: "discardederr",
	Doc:  "report blank assignments that discard a trailing error from a call into this module",
	Run:  runDiscardedErr,
}

func runDiscardedErr(pass *analysis.Pass) (any, error) {
	errType := types.Universe.Lookup("error").Type()
	for _, file := range productionFiles(pass) {
		ast.Inspect(file, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
				return true
			}
			call, ok := ast.Unparen(assign.Rhs[0]).(*ast.CallExpr)
			if !ok {
				return true
			}
			lastLHS, ok := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)
			if !ok || lastLHS.Name != "_" {
				return true
			}
			tv, ok := pass.TypesInfo.Types[call]
			if !ok || tv.Type == nil {
				return true
			}
			var lastResultType types.Type
			if tup, ok := tv.Type.(*types.Tuple); ok {
				if tup.Len() != len(assign.Lhs) || tup.Len() == 0 {
					return true
				}
				lastResultType = tup.At(tup.Len() - 1).Type()
			} else {
				if len(assign.Lhs) != 1 {
					return true
				}
				lastResultType = tv.Type
			}
			if !types.Implements(lastResultType, errType.Underlying().(*types.Interface)) {
				return true
			}
			callee := calledOwnModuleFunc(pass, call)
			if callee == nil {
				return true
			}
			if isMethod(callee) && allowedCleanupMethods[callee.Name()] {
				return true
			}
			pass.Reportf(assign.Pos(), "discarded error from %s", callee.FullName())
			return true
		})
	}
	return nil, nil
}

func isMethod(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	return ok && sig.Recv() != nil
}

func calledOwnModuleFunc(pass *analysis.Pass, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch fn := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fn
	case *ast.SelectorExpr:
		id = fn.Sel
	case *ast.IndexExpr:
		switch x := ast.Unparen(fn.X).(type) {
		case *ast.SelectorExpr:
			id = x.Sel
		case *ast.Ident:
			id = x
		}
	case *ast.IndexListExpr:
		switch x := ast.Unparen(fn.X).(type) {
		case *ast.SelectorExpr:
			id = x.Sel
		case *ast.Ident:
			id = x
		}
	}
	if id == nil {
		return nil
	}
	fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil {
		return nil
	}
	if !strings.HasPrefix(fn.Pkg().Path(), ownModulePrefix) {
		return nil
	}
	return fn
}

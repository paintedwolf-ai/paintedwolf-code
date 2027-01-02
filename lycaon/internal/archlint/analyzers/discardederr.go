package analyzers

import (
	"go/ast"
	"go/token"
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

// DiscardedErr reports blank assignments, bare statement calls, and defer/go
// statements that discard the trailing error returned by a call into our own
// module. Calls through function fields, variables, or closures are beyond this
// check.
var DiscardedErr = &analysis.Analyzer{
	Name: "discardederr",
	Doc:  "report blank assignments, bare calls, and defer/go statements that discard a trailing error from a call into this module (function fields and closures are out of scope)",
	Run:  runDiscardedErr,
}

func runDiscardedErr(pass *analysis.Pass) (any, error) {
	errIface := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	for _, file := range productionFiles(pass) {
		ast.Inspect(file, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if len(stmt.Rhs) != 1 || len(stmt.Lhs) == 0 {
					return true
				}
				call, ok := ast.Unparen(stmt.Rhs[0]).(*ast.CallExpr)
				if !ok {
					return true
				}
				lastLHS, ok := stmt.Lhs[len(stmt.Lhs)-1].(*ast.Ident)
				if !ok || lastLHS.Name != "_" {
					return true
				}
				checkDiscardedCall(pass, errIface, stmt.Pos(), call, len(stmt.Lhs))
			case *ast.ExprStmt:
				call, ok := ast.Unparen(stmt.X).(*ast.CallExpr)
				if !ok {
					return true
				}
				checkDiscardedCall(pass, errIface, stmt.Pos(), call, -1)
			case *ast.DeferStmt:
				checkDiscardedCall(pass, errIface, stmt.Pos(), stmt.Call, -1)
			case *ast.GoStmt:
				checkDiscardedCall(pass, errIface, stmt.Pos(), stmt.Call, -1)
			}
			return true
		})
	}
	return nil, nil
}

func checkDiscardedCall(pass *analysis.Pass, errIface *types.Interface, pos token.Pos, call *ast.CallExpr, lhsCount int) {
	tv, ok := pass.TypesInfo.Types[call]
	if !ok || tv.Type == nil {
		return
	}
	var lastResultType types.Type
	if tup, ok := tv.Type.(*types.Tuple); ok {
		if tup.Len() == 0 || (lhsCount >= 0 && tup.Len() != lhsCount) {
			return
		}
		lastResultType = tup.At(tup.Len() - 1).Type()
	} else {
		if lhsCount >= 0 && lhsCount != 1 {
			return
		}
		lastResultType = tv.Type
	}
	if !types.Implements(lastResultType, errIface) {
		return
	}
	callee := calledOwnModuleFunc(pass, call)
	if callee == nil {
		return
	}
	if isMethod(callee) && allowedCleanupMethods[callee.Name()] {
		return
	}
	pass.Reportf(pos, "discarded error from %s", callee.FullName())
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

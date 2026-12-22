package outbox

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// A transaction parameter belongs to its own declaration. An unrelated
// local with the same spelling must never count as that transaction.
func heldTransactions(fn *ast.FuncDecl, info *types.Info) map[types.Object]bool {
	held := map[types.Object]bool{}
	record := func(id *ast.Ident) {
		obj := info.ObjectOf(id)
		if obj == nil {
			return
		}
		ptr, ok := types.Unalias(obj.Type()).(*types.Pointer)
		if !ok {
			return
		}
		named, ok := types.Unalias(ptr.Elem()).(*types.Named)
		if ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "database/sql" && named.Obj().Name() == "Tx" {
			held[obj] = true
		}
	}
	parameters := func(fn *ast.FuncType) {
		for _, param := range fn.Params.List {
			for _, id := range param.Names {
				record(id)
			}
		}
	}
	parameters(fn.Type)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			parameters(node.Type)
		case *ast.AssignStmt:
			if len(node.Lhs) == 0 || len(node.Rhs) != 1 {
				return true
			}
			call, ok := node.Rhs[0].(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "BeginTx" {
				return true
			}
			if id, ok := node.Lhs[0].(*ast.Ident); ok {
				record(id)
			}
		}
		return true
	})
	return held
}

type enqueueSite struct {
	pos    token.Pos
	key    string
	arg    string
	heldTx bool
}

func enqueueTxSite(key string, call *ast.CallExpr, info *types.Info, held map[types.Object]bool) enqueueSite {
	site := enqueueSite{pos: call.Pos(), key: key, arg: "<missing>"}
	if len(call.Args) < 2 {
		return site
	}
	arg := ast.Unparen(call.Args[1])
	if id, ok := arg.(*ast.Ident); ok {
		site.arg = id.Name
		site.heldTx = held[info.ObjectOf(id)]
	} else {
		site.arg = fmt.Sprintf("%T", arg)
	}
	return site
}

package outbox

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// Resolve the selected method, including methods promoted through db.ReadHandle.
// An unrelated BeginTx can return *sql.Tx without acquiring a transaction.
func beginsTransaction(expr ast.Expr, info *types.Info) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || info.Selections[sel] == nil {
		return false
	}
	fn, ok := info.Selections[sel].Obj().(*types.Func)
	if !ok {
		return false
	}
	switch fn.FullName() {
	case "(*database/sql.DB).BeginTx", "(*database/sql.Conn).BeginTx",
		"(" + lycaonModule + "/internal/db.Handle).BeginTx", "(*" + lycaonModule + "/internal/db.Store).BeginTx":
		return true
	}
	return false
}

// A transaction must come from a parameter or a preceding acquisition in an
// enclosing block. Track the exact variable up to this use, including writes
// inside nested blocks and escapes through an address.
func heldTransaction(fn *ast.FuncDecl, info *types.Info, arg *ast.Ident) bool {
	obj := info.ObjectOf(arg)
	if obj == nil {
		return false
	}
	ptr, ok := types.Unalias(obj.Type()).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "database/sql" || named.Obj().Name() != "Tx" {
		return false
	}
	isArg := func(expr ast.Expr) bool {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		return ok && info.ObjectOf(id) == obj
	}
	eligible := map[ast.Stmt]bool{}
	held, changed := false, false
	ast.Inspect(fn, func(n ast.Node) bool {
		if n == nil || n.Pos() >= arg.Pos() {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncType:
			for _, param := range node.Params.List {
				for _, id := range param.Names {
					if isArg(id) {
						held = true
					}
				}
			}
		case *ast.BlockStmt:
			if node.End() > arg.Pos() {
				for _, stmt := range node.List {
					if stmt.End() < arg.Pos() {
						eligible[stmt] = true
					}
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range node.Lhs {
				if isArg(lhs) {
					if held || !eligible[node] || i != 0 || len(node.Rhs) != 1 || !beginsTransaction(node.Rhs[0], info) {
						changed = true
					}
					held = true
				}
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND && isArg(node.X) {
				changed = true
			}
		case *ast.RangeStmt:
			if isArg(node.Key) || isArg(node.Value) {
				changed = true
			}
		}
		return !changed
	})
	return held && !changed
}

type enqueueSite struct {
	pos    token.Pos
	key    string
	arg    string
	heldTx bool
}

func enqueueTxSite(key string, call *ast.CallExpr, info *types.Info, fn *ast.FuncDecl) enqueueSite {
	site := enqueueSite{pos: call.Pos(), key: key, arg: "<missing>"}
	if len(call.Args) < 2 {
		return site
	}
	arg := ast.Unparen(call.Args[1])
	if id, ok := arg.(*ast.Ident); ok {
		site.arg = id.Name
		site.heldTx = heldTransaction(fn, info, id)
	} else {
		site.arg = fmt.Sprintf("%T", arg)
	}
	return site
}

package forbiddencalls

import (
	"go/ast"
	"go/token"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// waitResults protects the order of the close: what a service uses is released
// once the service has ended, so a wait that its time cuts short must say so.
var waitResults = []invariants.Invariant{{
	Name:    "a-wait-says-when-its-time-ended",
	Anchors: []invariants.Anchor{invariants.Package("internal/workscope")},
	Check: func(r *invariants.Run) {
		waits := 0
		for _, file := range r.GoFiles(invariants.Production, "internal") {
			for _, decl := range file.Syntax().Decls {
				end, ok := decl.(*ast.FuncDecl)
				if !ok || end.Recv == nil || end.Body == nil || !slices.Contains(waitMethods, end.Name.Name) {
					continue
				}
				cut := cutShortWait(end)
				if cut == nil {
					continue
				}
				waits++
				if end.Type.Results.NumFields() == 0 {
					r.ReportAt(cut.Pos(), "%s returns when its context ends and hides that the work still runs; return the context's error", end.Name.Name)
				}
			}
		}
		r.Expect(waits, "methods in internal whose wait a context ends")
	},
}}

var waitMethods = []string{"Close", "Drain", "Join", "Shutdown", "Stop", "Wait", "WaitContext"}

// cutShortWait returns the select that lets method return once its context has
// ended: that case returns, or nothing follows the select.
func cutShortWait(method *ast.FuncDecl) *ast.SelectStmt {
	contexts := map[string]bool{}
	for _, field := range method.Type.Params.List {
		if sel, ok := field.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" {
			for _, name := range field.Names {
				contexts[name.Name] = true
			}
		}
	}
	var last token.Pos
	var waits []*ast.SelectStmt
	ast.Inspect(method.Body, func(n ast.Node) bool {
		if stmt, ok := n.(ast.Stmt); ok {
			last = max(last, stmt.Pos())
		}
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.SelectStmt:
			waits = append(waits, n)
		}
		return true
	})
	for _, wait := range waits {
		for _, clause := range wait.Body.List {
			comm := clause.(*ast.CommClause)
			if endsWith(comm.Comm, contexts) && (returns(comm.Body) || last < wait.End()) {
				return wait
			}
		}
	}
	return nil
}

// endsWith reports whether comm receives from the Done channel of a context.
func endsWith(comm ast.Stmt, contexts map[string]bool) bool {
	expr, ok := comm.(*ast.ExprStmt)
	if !ok {
		return false
	}
	receive, ok := expr.X.(*ast.UnaryExpr)
	if !ok {
		return false
	}
	call, ok := receive.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	done, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || done.Sel.Name != "Done" {
		return false
	}
	ctx, ok := done.X.(*ast.Ident)
	return ok && contexts[ctx.Name]
}

func returns(body []ast.Stmt) bool {
	if len(body) == 0 {
		return false
	}
	_, ok := body[len(body)-1].(*ast.ReturnStmt)
	return ok
}

package forbiddencalls

import (
	"go/ast"
	"go/token"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// silentWaits protects the order of the close: what work uses is released once
// the work has ended, so a wait that its context cuts short must say so. It
// judges a function by its signature and by what it does when its context ends.
var silentWaits = []invariants.Invariant{{
	Name:    "a-wait-says-when-its-context-ended-it",
	Anchors: []invariants.Anchor{invariants.Package("internal/workscope")},
	Check: func(r *invariants.Run) {
		waits := 0
		for _, file := range r.GoFiles(invariants.Production, "internal") {
			for _, decl := range file.Syntax().Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				for _, wait := range contextWaits(fn) {
					waits++
					if fn.Type.Results.NumFields() == 0 && wait.silent && wait.last {
						r.ReportAt(wait.at, "%s returns when its context ends and hides that what it waits for still runs; return the context's error", fn.Name.Name)
					}
				}
			}
		}
		r.Expect(waits, "waits in internal that a context can end")
	},
}}

// contextWait is a select, outside loops and function literals, that only
// receives and that the end of a context parameter can finish.
type contextWait struct {
	at token.Pos
	// silent: the context's case does nothing but log or return.
	silent bool
	// last: the function ends with that case.
	last bool
}

func contextWaits(fn *ast.FuncDecl) []contextWait {
	contexts := map[string]bool{}
	for _, field := range fn.Type.Params.List {
		if sel, ok := field.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" {
			for _, name := range field.Names {
				contexts[name.Name] = true
			}
		}
	}
	var last token.Pos
	var selects []*ast.SelectStmt
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if stmt, ok := n.(ast.Stmt); ok {
			last = max(last, stmt.Pos())
		}
		switch n := n.(type) {
		case *ast.FuncLit, *ast.ForStmt, *ast.RangeStmt:
			return false
		case *ast.SelectStmt:
			selects = append(selects, n)
		}
		return true
	})
	var out []contextWait
	for _, wait := range selects {
		ended := endedCase(wait, contexts)
		if ended == nil {
			continue
		}
		silent, returns := silentBody(ended.Body)
		out = append(out, contextWait{at: ended.Pos(), silent: silent, last: returns || last < wait.End()})
	}
	return out
}

// endedCase returns the case of wait that receives from a context's Done
// channel. A select that also sends or has a default case is not a wait for
// something to end.
func endedCase(wait *ast.SelectStmt, contexts map[string]bool) *ast.CommClause {
	var ended *ast.CommClause
	for _, clause := range wait.Body.List {
		comm := clause.(*ast.CommClause)
		switch stmt := comm.Comm.(type) {
		case nil, *ast.SendStmt:
			return nil
		case *ast.ExprStmt:
			if receivesDone(stmt.X, contexts) {
				ended = comm
			}
		}
	}
	return ended
}

func receivesDone(expr ast.Expr, contexts map[string]bool) bool {
	receive, ok := expr.(*ast.UnaryExpr)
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

func silentBody(body []ast.Stmt) (silent, returns bool) {
	for _, stmt := range body {
		switch stmt := stmt.(type) {
		case *ast.ReturnStmt:
			return true, true
		case *ast.ExprStmt:
			call, ok := stmt.X.(*ast.CallExpr)
			if !ok {
				return false, false
			}
			callee, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return false, false
			}
			if pkg, ok := callee.X.(*ast.Ident); !ok || pkg.Name != "slog" {
				return false, false
			}
		default:
			return false, false
		}
	}
	return true, false
}

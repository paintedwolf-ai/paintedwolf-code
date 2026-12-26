package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// observerDelivery protects withdrawal: a producer that calls observers from a
// container of its own has to copy it first, and the copy calls observers that
// have withdrawn meanwhile. observerset.Set looks each one up at its turn.
var observerDelivery = []invariants.Invariant{{
	Name:    "withdrawable-observers-live-in-a-set",
	Anchors: []invariants.Anchor{invariants.Package("internal/observerset")},
	Check: func(r *invariants.Run) {
		registrations := 0
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for _, file := range pkg.Syntax() {
				for _, decl := range file.Decls {
					fn, ok := decl.(*ast.FuncDecl)
					if !ok || fn.Body == nil {
						continue
					}
					observers := withdrawableCallbacks(pkg.Info, fn)
					if len(observers) == 0 {
						continue
					}
					registrations++
					for _, stored := range callbacksKeptInContainers(pkg.Info, fn.Body, observers) {
						r.ReportAt(stored.Pos(), "%s keeps a withdrawable observer in a container of its own; add it to an observerset.Set", fn.Name.Name)
					}
				}
			}
		}
		r.Expect(registrations, "functions that take a callback and return its withdrawal")
	},
}}

// withdrawableCallbacks returns fn's callback parameters when fn also returns
// a func() that can withdraw them.
func withdrawableCallbacks(info *types.Info, fn *ast.FuncDecl) map[types.Object]bool {
	obj, ok := info.Defs[fn.Name].(*types.Func)
	if !ok {
		return nil
	}
	sig := obj.Type().(*types.Signature)
	withdraws := false
	for result := range sig.Results().Variables() {
		out, ok := result.Type().Underlying().(*types.Signature)
		withdraws = withdraws || ok && out.Params().Len() == 0 && out.Results().Len() == 0
	}
	if !withdraws {
		return nil
	}
	callbacks := map[types.Object]bool{}
	for param := range sig.Params().Variables() {
		if _, ok := param.Type().Underlying().(*types.Signature); ok {
			callbacks[param] = true
		}
	}
	return callbacks
}

// callbacksKeptInContainers returns the assignments that put one of callbacks,
// bare or inside a composite value, into a map or a slice.
func callbacksKeptInContainers(info *types.Info, body *ast.BlockStmt, callbacks map[types.Object]bool) []ast.Expr {
	carries := func(expr ast.Expr) bool {
		found := false
		ast.Inspect(expr, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				// Calling the observer stores its answer, not the observer.
				if id, ok := ast.Unparen(n.Fun).(*ast.Ident); ok && callbacks[info.Uses[id]] {
					return false
				}
			case *ast.Ident:
				found = found || callbacks[info.Uses[n]]
			}
			return true
		})
		return found
	}
	var kept []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, value := range assign.Rhs {
			if _, indexed := ast.Unparen(assign.Lhs[i]).(*ast.IndexExpr); indexed && carries(value) {
				kept = append(kept, value)
				continue
			}
			call, ok := ast.Unparen(value).(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				continue
			}
			id, ok := ast.Unparen(call.Fun).(*ast.Ident)
			if !ok {
				continue
			}
			if builtin, ok := info.Uses[id].(*types.Builtin); !ok || builtin.Name() != "append" {
				continue
			}
			for _, element := range call.Args[1:] {
				if carries(element) {
					kept = append(kept, element)
				}
			}
		}
		return true
	})
	return kept
}

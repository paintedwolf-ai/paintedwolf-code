package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// The reader that Hijack returns may already hold bytes the client sent. A
// caller that drops it loses them without an error.
var hijackedReader = []invariants.Invariant{{
	Name:    "hijacked-reader-is-kept",
	Anchors: []invariants.Anchor{invariants.Func("internal/connio", "EarlyReader")},
	Check: func(r *invariants.Run) {
		calls := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			kept := make(map[*ast.CallExpr]bool)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					if len(node.Lhs) != 3 || len(node.Rhs) != 1 {
						return true
					}
					if call, ok := node.Rhs[0].(*ast.CallExpr); ok {
						reader, named := node.Lhs[1].(*ast.Ident)
						kept[call] = !named || reader.Name != "_"
					}
				case *ast.ReturnStmt:
					for _, result := range node.Results {
						if call, ok := result.(*ast.CallExpr); ok {
							kept[call] = true
						}
					}
				case *ast.CallExpr:
					selector, ok := node.Fun.(*ast.SelectorExpr)
					if !ok || selector.Sel.Name != "Hijack" || len(node.Args) != 0 {
						return true
					}
					calls++
					if !kept[node] {
						r.ReportAt(node.Pos(), "Hijack returns a reader that can hold bytes already sent; read them with connio.EarlyReader")
					}
				}
				return true
			})
		}
		r.Expect(calls, "calls of Hijack")
	},
}}

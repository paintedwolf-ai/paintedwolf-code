package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerPaths = []invariants.Invariant{{
	Name:    "worker-paths-keep-their-spelling",
	Anchors: []invariants.Anchor{invariants.Decl("internal/layeredfs", "QualifiedPath.Rel")},
	Check: func(r *invariants.Run) {
		const dir = "internal/layeredfs"
		pkg := r.TypedPackage(dir).Types
		path := pkg.Scope().Lookup("QualifiedPath")
		if path == nil {
			r.Fatalf("cannot resolve QualifiedPath")
			return
		}
		field, _, _ := types.LookupFieldOrMethod(path.Type(), false, pkg, "Rel")
		if field == nil {
			r.Fatalf("cannot resolve QualifiedPath.Rel")
			return
		}
		var trims []invariants.Identity
		for _, name := range []string{"TrimSpace", "Trim", "TrimLeft", "TrimRight", "TrimFunc", "TrimLeftFunc", "TrimRightFunc"} {
			trims = append(trims, invariants.Identity{Pkg: "strings", Name: name})
		}
		for _, group := range r.TypedPackages(dir) {
			syntax := group.Syntax()
			for i, file := range group.Files {
				r.RefsTo(file, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						return
					}
					call := ref.Node.(*ast.CallExpr)
					if len(call.Args) == 0 {
						return
					}
					sel, ok := ast.Unparen(call.Args[0]).(*ast.SelectorExpr)
					if ok && group.Info.Uses[sel.Sel] == field {
						r.ReportAt(sel.Pos(), "trimming QualifiedPath.Rel can select a different file")
					}
				}, trims...)
			}
		}
	},
}}

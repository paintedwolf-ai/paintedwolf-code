package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerPaths = []invariants.Invariant{{
	Name: "worker-paths-keep-their-spelling",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/layeredfs", "QualifiedPath.Rel"),
		invariants.Decl("internal/sandbox", "SurveyEntry.Rel"),
		invariants.Decl("internal/sourcecatalog", "Entry.Path"),
		invariants.Decl("internal/sourcecatalog", "Entry.Parent"),
	},
	Check: func(r *invariants.Run) {
		fields := make(map[types.Object]bool)
		record := func(dir, name string, members ...string) {
			pkg := r.TypedPackage(dir).Types
			decl := pkg.Scope().Lookup(name)
			if decl == nil {
				r.Fatalf("cannot resolve %s.%s", dir, name)
				return
			}
			for _, member := range members {
				field, _, _ := types.LookupFieldOrMethod(decl.Type(), false, pkg, member)
				if field == nil {
					r.Fatalf("cannot resolve %s.%s", name, member)
					return
				}
				fields[field] = true
			}
		}
		record("internal/layeredfs", "QualifiedPath", "Rel")
		record("internal/sandbox", "SurveyEntry", "Rel")
		record("internal/sourcecatalog", "Entry", "Path", "Parent")
		var trims []invariants.Identity
		for _, name := range []string{"TrimSpace", "Trim", "TrimLeft", "TrimRight", "TrimFunc", "TrimLeftFunc", "TrimRightFunc"} {
			trims = append(trims, invariants.Identity{Pkg: "strings", Name: name})
		}
		for _, group := range r.TypedPackages(invariants.Source...) {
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
					if ok && fields[group.Info.Uses[sel.Sel]] {
						r.ReportAt(sel.Pos(), "trimming a recorded name can select a different file")
					}
				}, trims...)
			}
		}
	},
}}

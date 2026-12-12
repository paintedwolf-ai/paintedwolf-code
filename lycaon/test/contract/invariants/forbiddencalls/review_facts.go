package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const toolRejectionPkg = "github.com/lycaon/lycaon/internal/toolrejection"

var reviewFacts = []invariants.Invariant{{
	// ReviewDetails carries authoritative review refusal observations into OAR.
	// Resolving the actual go/types symbol blocks both direct calls and indirect
	// function-value references outside the review domain.
	Name:    "review-details-minted-only-in-review-domain",
	Anchors: []invariants.Anchor{invariants.Func("internal/toolrejection", "NewReviewDetails")},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				if invariants.Under(f, "internal/workflow/review") || invariants.Under(f, "internal/toolrejection") {
					continue
				}
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					ident, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					fn, ok := pkg.Info.Uses[ident].(*types.Func)
					if !ok || fn.Pkg() == nil {
						return true
					}
					if fn.Pkg().Path() == toolRejectionPkg && fn.Name() == "NewReviewDetails" {
						r.ReportAt(ident.Pos(), "toolrejection.NewReviewDetails referenced outside internal/workflow/review")
					}
					return true
				})
			}
		}
	},
}}

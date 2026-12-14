package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const reviewMintPkg = "github.com/lycaon/lycaon/internal/workflow/review/internal/reviewmint"

var reviewFacts = []invariants.Invariant{{
	// ReviewDetails carries authoritative review refusal observations into OAR.
	// Compile-time internal/ visibility already confines reviewmint to internal/workflow/review;
	// this invariant additionally verifies no indirect or unexpected reference escapes.
	Name:    "review-details-minted-only-in-review-domain",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/review/internal/reviewmint", "Mint")},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				if invariants.Under(f, "internal/workflow/review") {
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
					if fn.Pkg().Path() == reviewMintPkg && fn.Name() == "Mint" {
						r.ReportAt(ident.Pos(), "reviewmint.Mint referenced outside internal/workflow/review")
					}
					return true
				})
			}
		}
	},
}}

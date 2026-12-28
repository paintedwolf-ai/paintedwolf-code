package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	reviewMintPkg       = "github.com/lycaon/lycaon/internal/workflow/review/internal/reviewmint"
	reviewDetailsPkg    = "github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
	reviewPkg           = "github.com/lycaon/lycaon/internal/workflow/review"
	reviewMintDoor      = "internal/workflow/review/facts.generated.go:projectReviewDetails"
	reviewProjectorDoor = "internal/workflow/review/submit_verdict_tool.go:rejectSubmitVerdict"
)

var reviewFacts = []invariants.Invariant{{
	// ReviewDetails carries authoritative review refusal observations into OAR.
	// Compile-time internal/ visibility confines reviewmint.Permit to internal/workflow/review;
	// this invariant restricts all direct and indirect references to IssuePermit, Mint, and
	// projectReviewDetails to the generated projection function and its sole verdict-rejection
	// caller, and requires positive production use of every link in the chain.
	Name:  "review-details-minted-only-in-review-domain",
	Claim: "ReviewDetails carries authoritative review refusal observations into OAR.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workflow/review/internal/reviewmint", "IssuePermit"),
		invariants.Func("internal/workflow/review/reviewdetails", "Mint"),
		invariants.Func("internal/workflow/review", "projectReviewDetails"),
		invariants.Func("internal/workflow/review", "rejectSubmitVerdict"),
	},
	Check: func(r *invariants.Run) {
		var permitRefs, mintRefs, projectorRefs int
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					ident, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					fn, ok := pkg.Info.Uses[ident].(*types.Func)
					if !ok || fn.Pkg() == nil {
						return true
					}
					site := f.Site(ident.Pos())
					switch {
					case fn.Pkg().Path() == reviewMintPkg && fn.Name() == "IssuePermit":
						if site == reviewMintDoor {
							permitRefs++
							return true
						}
						r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ident.Pos())}, "reviewmint.IssuePermit referenced at %s; allowed only in %s", site, reviewMintDoor)
					case fn.Pkg().Path() == reviewDetailsPkg && fn.Name() == "Mint":
						if site == reviewMintDoor {
							mintRefs++
							return true
						}
						r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ident.Pos())}, "reviewdetails.Mint referenced at %s; allowed only in %s", site, reviewMintDoor)
					case fn.Pkg().Path() == reviewPkg && fn.Name() == "projectReviewDetails":
						if site == reviewProjectorDoor {
							projectorRefs++
							return true
						}
						r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ident.Pos())}, "projectReviewDetails referenced at %s; allowed only in %s", site, reviewProjectorDoor)
					}
					return true
				})
			}
		}
		if permitRefs == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "expected positive production reference to reviewmint.IssuePermit in %s", reviewMintDoor)
		}
		if mintRefs == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "expected positive production reference to reviewdetails.Mint in %s", reviewMintDoor)
		}
		if projectorRefs == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "expected positive production reference to projectReviewDetails in %s", reviewProjectorDoor)
		}
	},
}}

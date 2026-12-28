package forbiddencalls

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var closeoutObservations = []invariants.Invariant{{
	// Closeout observations exposed on /harness/llm/pending must originate from
	// the single closeoutassembly snapshot rendered into the synthesis-evidence
	// inject, with no second derivation elsewhere in production code.
	Name:  "closeout-observations-use-single-assembly-source",
	Claim: "Closeout observations exposed on /harness/llm/pending must originate from the single closeoutassembly snapshot rendered into the synthesis-evidence inject, with no second derivation elsewhere in production code.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/llm/modelcall", "CloseoutObservations"),
		invariants.Func("internal/session/closeoutassembly", "executionObservationPayload"),
		invariants.Decl("internal/api", "harnessPendingDTO"),
	},
	Check: func(r *invariants.Run) {
		constructions := 0
		summaryCalls := 0
		for _, pkg := range r.TypedPackages("internal", "cmd", "pkg") {
			pkgPath := pkg.Types.Path()
			inOwner := pkgPath == "github.com/lycaon/lycaon/internal/session/closeoutassembly"
			for i, file := range pkg.Syntax() {
				ast.Inspect(file, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.CompositeLit:
						t := pkg.Info.TypeOf(node)
						if named, ok := t.(*types.Named); ok &&
							named.Obj().Pkg() != nil &&
							named.Obj().Pkg().Path() == "github.com/lycaon/lycaon/internal/llm/modelcall" &&
							named.Obj().Name() == "CloseoutObservations" {
							constructions++
							if !inOwner {
								r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(node.Pos())}, "modelcall.CloseoutObservations constructed outside internal/session/closeoutassembly; propagate the single assembly snapshot instead")
							}
						}
					case *ast.CallExpr:
						res := r.ResolveCall(pkg.Files[i], node)
						if res.IsResolved() && res.Object.Name == "AssemblyVerificationSummary" {
							summaryCalls++
							if !inOwner && !strings.HasPrefix(pkgPath, "github.com/lycaon/lycaon/internal/session/verification") {
								r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(node.Pos())}, "AssemblyVerificationSummary called outside internal/session/closeoutassembly; do not derive a second closeout observation snapshot")
							}
						}
					}
					return true
				})
			}
		}
		r.Expect(constructions, "modelcall.CloseoutObservations constructions in production code")
		r.Expect(summaryCalls, "AssemblyVerificationSummary calls in production code")
	},
}}

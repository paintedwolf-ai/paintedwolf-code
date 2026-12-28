package enumclosure

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var approvalSubjectKindsRule = invariants.Invariant{
	Name: "approval-subject-kinds-are-listed",
	Anchors: []invariants.Anchor{
		invariants.Decl("pkg/api", "ApprovalSubjectKind"),
		invariants.Decl("pkg/api", "AllApprovalSubjectKinds"),
	},
	Check: approvalSubjectKindsAreListed,
}

// Every ApprovalSubjectKind constant in pkg/api is listed exactly once in
// pkg/api.AllApprovalSubjectKinds and vice versa.
func approvalSubjectKindsAreListed(r *invariants.Run) {
	declared := typedConsts(r, "pkg/api", "ApprovalSubjectKind")
	listed := sliceElementIdents(r, r.Declaration("pkg/api", "AllApprovalSubjectKinds").Node)
	r.Expect(len(listed), "AllApprovalSubjectKinds entries")
	compareConstRegistrationBothWays(r, "pkg/api", "AllApprovalSubjectKinds", declared, listed)
}

func sliceElementIdents(r *invariants.Run, node ast.Node) []string {
	var out []string
	ast.Inspect(node, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if _, isSlice := lit.Type.(*ast.ArrayType); !isSlice {
			return true
		}
		for _, elt := range lit.Elts {
			switch val := elt.(type) {
			case *ast.Ident:
				out = append(out, val.Name)
			case *ast.SelectorExpr:
				out = append(out, val.Sel.Name)
			default:
				r.ReportAt(elt.Pos(), "expected a named ApprovalSubjectKind constant")
			}
		}
		return false
	})
	return out
}

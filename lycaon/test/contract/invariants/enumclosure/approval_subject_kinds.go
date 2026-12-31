package enumclosure

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var approvalSubjectKindsRule = invariants.Invariant{
	Name:  "approval-subject-kinds-are-listed",
	Claim: "Every ApprovalSubjectKind constant in pkg/api is listed once in AllApprovalSubjectKinds, and every entry binds to a declared constant.",
	Anchors: []invariants.Anchor{
		invariants.Decl("pkg/api", "ApprovalSubjectKind"),
		invariants.Decl("pkg/api", "AllApprovalSubjectKinds"),
	},
	Check: approvalSubjectKindsAreListed,
}

type listedConst struct {
	name string
	pos  token.Pos
}

// Every ApprovalSubjectKind constant in pkg/api is listed exactly once in
// pkg/api.AllApprovalSubjectKinds and vice versa.
func approvalSubjectKindsAreListed(r *invariants.Run) {
	pkg := r.TypedPackage("pkg/api")
	declared := typedConsts(r, "pkg/api", "ApprovalSubjectKind")
	declaredByObj := make(map[types.Object]string, len(declared))
	for name, c := range declared {
		declaredByObj[c] = name
	}

	decl := r.Declaration("pkg/api", "AllApprovalSubjectKinds")
	fn, ok := decl.Node.(*ast.FuncDecl)
	if !ok || fn.Body == nil {
		r.ReportAt(decl.Node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-not-func"}, "pkg/api.AllApprovalSubjectKinds must be a function returning []ApprovalSubjectKind")
		return
	}

	lit, ok := returnedSliceLiteral(r, fn.Body)
	if !ok {
		return
	}
	r.Expect(len(lit.Elts), "AllApprovalSubjectKinds entries")

	listed := make([]listedConst, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		obj := boundObject(pkg.Info, elt)
		name, ok := declaredByObj[obj]
		if !ok {
			r.ReportAt(elt.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-unbound-entry"}, "pkg/api.AllApprovalSubjectKinds entry must bind to a declared pkg/api.ApprovalSubjectKind constant")
			continue
		}
		listed = append(listed, listedConst{name: name, pos: elt.Pos()})
	}

	seen := make(map[string]bool, len(listed))
	listedNames := make([]string, 0, len(listed))
	for _, item := range listed {
		if seen[item.name] {
			r.ReportAt(item.pos, invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-duplicate:" + item.name}, "pkg/api.AllApprovalSubjectKinds lists %s more than once", item.name)
		}
		seen[item.name] = true
		listedNames = append(listedNames, item.name)
	}
	for _, name := range sortedKeys(declared) {
		if !slices.Contains(listedNames, name) {
			r.ReportAt(declared[name].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-missing:" + name}, "pkg/api.%s is declared but missing from AllApprovalSubjectKinds", name)
		}
	}
}

func returnedSliceLiteral(r *invariants.Run, body *ast.BlockStmt) (*ast.CompositeLit, bool) {
	var returns []*ast.ReturnStmt
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isFuncLit := n.(*ast.FuncLit); isFuncLit {
			return false
		}
		if ret, ok := n.(*ast.ReturnStmt); ok {
			returns = append(returns, ret)
			return false
		}
		return true
	})
	if len(returns) != 1 || len(returns[0].Results) != 1 {
		r.ReportAt(body.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-return-count"}, "pkg/api.AllApprovalSubjectKinds must have a single return statement returning a slice literal")
		return nil, false
	}
	expr := ast.Unparen(returns[0].Results[0])
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		r.ReportAt(expr.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-not-composite"}, "pkg/api.AllApprovalSubjectKinds must return a slice literal of ApprovalSubjectKind constants")
		return nil, false
	}
	if _, isSlice := lit.Type.(*ast.ArrayType); !isSlice {
		r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "approval-subject-kinds-not-slice"}, "pkg/api.AllApprovalSubjectKinds must return a slice literal of ApprovalSubjectKind constants")
		return nil, false
	}
	return lit, true
}

func boundObject(info *types.Info, expr ast.Expr) types.Object {
	if info == nil {
		return nil
	}
	switch v := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return info.Uses[v]
	case *ast.SelectorExpr:
		return info.Uses[v.Sel]
	default:
		return nil
	}
}

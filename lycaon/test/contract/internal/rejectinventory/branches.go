package rejectinventory

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/ast/astutil"
)

// enclosingBranches records structural selectors only for conditions that
// enclose this emission. Earlier refusals are not the branch taken here.
func enclosingBranches(d funcDecl, node ast.Node) []string {
	path, _ := astutil.PathEnclosingInterval(d.file, node.Pos(), node.End())
	var branches []string
	seenIf := false
	for i := 1; i < len(path); i++ {
		switch parent := path[i].(type) {
		case *ast.FuncDecl, *ast.FuncLit:
			if len(branches) == 0 {
				return []string{"unconditional"}
			}
			return branches
		case *ast.IfStmt:
			prefix := "if "
			if path[i-1] == parent.Else {
				prefix = "else "
			}
			if seenIf {
				prefix = "outer " + prefix
			}
			seenIf = true
			condition := ast.Unparen(parent.Cond)
			switch expr := condition.(type) {
			case *ast.BinaryExpr:
				branches = append(branches, prefix+expr.Op.String())
			case *ast.UnaryExpr:
				branches = append(branches, prefix+expr.Op.String())
				if _, simple := expr.X.(*ast.Ident); simple {
					branches = append(branches, prefix+types.ExprString(expr))
				}
			}
			ast.Inspect(condition, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && d.pkg.TypesInfo.ObjectOf(id) != nil {
					branches = append(branches, prefix+id.Name)
				}
				return true
			})
		case *ast.CaseClause:
			if len(parent.List) == 0 {
				branches = append(branches, "default")
			}
			for _, expr := range parent.List {
				branches = append(branches, "case "+types.ExprString(expr))
			}
		}
	}
	return branches
}

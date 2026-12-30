package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const toolsPackage = "github.com/lycaon/lycaon/internal/tools"

// In preflight signatures, the first string before the argument map is
// the tool, followed by an optional profile and a typed tool context.
// Path and redirect reviews put the context first and do not take a tool.
func toolInput(fn *types.Func) types.Object {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "github.com/lycaon/lycaon/internal/toolexecution" {
		return nil
	}
	sig := fn.Type().(*types.Signature)
	params := sig.Params()
	if sig.Recv() == nil && fn.Name() == "approvalRuleDeniedReject" && params.Len() > 0 {
		return params.At(0)
	}
	if sig.Recv() != nil && namedToolType(sig.Recv().Type(), fn.Pkg().Path(), "Capabilities") &&
		contains([]string{"recordCapabilityRequested", "recordCapabilityDecision", "recordComposedSocketDecisions"}, fn.Name()) && params.Len() > 2 {
		return params.At(2)
	}
	var first types.Object
	args := false
	for i := 0; i < params.Len(); i++ {
		param := params.At(i)
		if namedToolType(param.Type(), toolsPackage, "ToolContext") {
			if args {
				return first
			}
			return nil
		}
		if first == nil && types.Identical(param.Type(), types.Typ[types.String]) {
			first = param
		}
		if m, ok := param.Type().Underlying().(*types.Map); ok && types.Identical(m.Key(), types.Typ[types.String]) && first != nil {
			args = true
		}
	}
	return nil
}

func namedToolType(t types.Type, path, name string) bool {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == path && named.Obj().Name() == name
}

func checkToolGate(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) {
	pkg := r.Types().Packages[f.Pkg]
	if pkg == nil {
		return
	}
	info := pkg.Info
	decl, _ := info.Defs[fn.Name].(*types.Func)
	inputs := map[types.Object]bool{}
	if param := toolInput(decl); param != nil {
		inputs[param] = true
	}
	isTool := func(expr ast.Expr) bool {
		expr = ast.Unparen(expr)
		if assertion, ok := expr.(*ast.TypeAssertExpr); ok {
			expr = ast.Unparen(assertion.X)
		}
		switch x := expr.(type) {
		case *ast.Ident:
			return inputs[info.ObjectOf(x)]
		case *ast.SelectorExpr:
			sel := info.Selections[x]
			return sel != nil && sel.Kind() == types.FieldVal && namedToolType(sel.Recv(), toolsPackage, "Invocation") &&
				(sel.Obj().Name() == "ToolName" || sel.Obj().Name() == "EntryTool")
		}
		return false
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range node.Rhs {
				if i < len(node.Lhs) && isTool(rhs) {
					if id, ok := node.Lhs[i].(*ast.Ident); ok && info.ObjectOf(id) != nil {
						inputs[info.ObjectOf(id)] = true
					}
				}
			}
		case *ast.ValueSpec:
			for i, rhs := range node.Values {
				if i < len(node.Names) && isTool(rhs) {
					inputs[info.ObjectOf(node.Names[i])] = true
				}
			}
		case *ast.BinaryExpr:
			if node.Op != token.EQL && node.Op != token.NEQ {
				return true
			}
			for _, side := range [][2]ast.Expr{{node.X, node.Y}, {node.Y, node.X}} {
				if !isTool(side[0]) {
					continue
				}
				value, status := r.StringValue(f, side[1], invariants.AcceptUse("comparing runtime identifiers does not hardcode a tool"))
				if status == invariants.StringConstant {
					r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "gates capability preflight on the tool name %q", value)
				}
			}
		case *ast.SwitchStmt:
			if node.Tag == nil || !isTool(node.Tag) || node.Body == nil {
				return true
			}
			for _, stmt := range node.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range cc.List {
					value, status := r.StringValue(f, expr, invariants.AcceptUse("comparing runtime identifiers does not hardcode a tool"))
					if status == invariants.StringConstant {
						r.ReportAt(expr.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(expr.Pos())}, "gates capability preflight on the tool name %q", value)
					}
				}
			}
		}
		return true
	})
}

package failclosed

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const toolsBindingDir = "internal/tools"

// bindingIdentitiesRefuseUnknownProviders requires every direct production call
// to ToolMeta.BindingIdentity to consume or propagate its (id, known) result.
func bindingIdentitiesRefuseUnknownProviders(r *invariants.Run) {
	toolsPkg := r.TypedPackage(toolsBindingDir)
	metaType, ok := toolsPkg.Types.Scope().Lookup("ToolMeta").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.ToolMeta is not a type", toolsBindingDir)
	}
	bindingObj, _, _ := types.LookupFieldOrMethod(metaType.Type(), false, toolsPkg.Types, "BindingIdentity")
	bindingFn, ok := bindingObj.(*types.Func)
	if !ok {
		r.Fatalf("%s.ToolMeta.BindingIdentity is not a method", toolsBindingDir)
	}

	calls := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for i, file := range pkg.Syntax() {
			if ast.IsGenerated(file) {
				continue
			}
			rel := pkg.Files[i].Rel
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Body != nil {
						calls += inspectBindingCalls(r, pkg, bindingFn, d.Body, rel+":"+d.Name.Name, d.Name.Name)
					}
				case *ast.GenDecl:
					if d.Tok == token.VAR {
						calls += inspectBindingCalls(r, pkg, bindingFn, d, rel, rel)
					}
				}
			}
		}
	}
	r.Expect(calls, "production callers of ToolMeta.BindingIdentity")
}

func inspectBindingCalls(r *invariants.Run, pkg *invariants.TypedPackage, bindingFn *types.Func, root ast.Node, key, owner string) int {
	calls := 0
	var stack []ast.Node
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok && typeutil.Callee(pkg.Info, call) == bindingFn {
			calls++
			if !bindingResultConsumed(call, stack) && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s must consume or propagate ToolMeta.BindingIdentity's known result", owner)
			}
		}
		stack = append(stack, n)
		return true
	})
	return calls
}

// bindingResultConsumed reports whether call's (id, known) tuple is bound
// without discarding known, or forwarded intact via return or call argument.
func bindingResultConsumed(call *ast.CallExpr, ancestors []ast.Node) bool {
	switch p := enclosingNonParen(ancestors).(type) {
	case *ast.AssignStmt:
		if len(p.Rhs) != 1 || ast.Unparen(p.Rhs[0]) != call || len(p.Lhs) != 2 {
			return false
		}
		id, ok := p.Lhs[1].(*ast.Ident)
		return !ok || id.Name != "_"
	case *ast.ValueSpec:
		if len(p.Values) != 1 || ast.Unparen(p.Values[0]) != call || len(p.Names) != 2 {
			return false
		}
		return p.Names[1].Name != "_"
	case *ast.ReturnStmt:
		return len(p.Results) == 1 && ast.Unparen(p.Results[0]) == call
	case *ast.CallExpr:
		return len(p.Args) == 1 && ast.Unparen(p.Args[0]) == call
	default:
		return false
	}
}

func enclosingNonParen(ancestors []ast.Node) ast.Node {
	for i := len(ancestors) - 1; i >= 0; i-- {
		if _, paren := ancestors[i].(*ast.ParenExpr); !paren {
			return ancestors[i]
		}
	}
	return nil
}

package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const toolsBindingDir = "internal/tools"

// Tool binding identities distinguish providers behind the same tool name:
// an MCP tool with an empty SourceID has an unknown binding identity (false)
// rather than sharing the empty identity used by native tools. Every
// production caller of ToolMeta.BindingIdentity must inspect its refusal
// boolean rather than discarding it, and InvocationTurn.RejectBinding must
// remain enforced in production execution.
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
	turnType, ok := toolsPkg.Types.Scope().Lookup("InvocationTurn").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.InvocationTurn is not a type", toolsBindingDir)
	}
	rejectObj, _, _ := types.LookupFieldOrMethod(turnType.Type(), false, toolsPkg.Types, "RejectBinding")
	rejectFn, ok := rejectObj.(*types.Func)
	if !ok {
		r.Fatalf("%s.InvocationTurn.RejectBinding is not a method", toolsBindingDir)
	}

	bindingCalls := 0
	rejectCalls := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for i, file := range pkg.Syntax() {
			if ast.IsGenerated(file) {
				continue
			}
			rel := pkg.Files[i].Rel
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				key := rel + ":" + fn.Name.Name
				ast.Inspect(fn, func(n ast.Node) bool {
					switch e := n.(type) {
					case *ast.CallExpr:
						callee := pkg.Callee(e)
						if callee == bindingFn {
							bindingCalls++
						}
						if callee == rejectFn {
							rejectCalls++
						}
					case *ast.AssignStmt:
						if len(e.Rhs) == 1 && len(e.Lhs) == 2 {
							if call, ok := ast.Unparen(e.Rhs[0]).(*ast.CallExpr); ok && pkg.Callee(call) == bindingFn {
								if id, ok := e.Lhs[1].(*ast.Ident); ok && id.Name == "_" && !r.Exempt(key) {
									r.ReportAt(e.Pos(), "%s discards ToolMeta.BindingIdentity's refusal of an unknown provider", fn.Name.Name)
								}
							}
						}
					}
					return true
				})
			}
		}
	}
	r.Expect(bindingCalls, "production callers of ToolMeta.BindingIdentity")
	r.Expect(rejectCalls, "production callers of InvocationTurn.RejectBinding")
}

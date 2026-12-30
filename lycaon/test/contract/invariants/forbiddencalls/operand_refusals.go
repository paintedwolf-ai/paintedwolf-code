package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	operandModule   = "github.com/lycaon/lycaon/"
	operandRefusals = "internal/tools/projectpaths/operand_refusal.go"
)

var operandRefusalReasons = []invariants.Invariant{{
	// The policy of a refused operand says why from its declared reason. The
	// functions of one file, and a PathError with its reason, make every such
	// refusal, so none reaches the model without a cause.
	Name:  "operand-refusals-declare-their-reason",
	Claim: "Operand refusals are built through internal/tools/projectpaths/operand_refusal.go or a PathError with a declared reason.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/policycode", "CommandOperandInvalid"),
		invariants.Func("internal/tools/projectpaths", "RefuseOperand"),
		invariants.Decl("internal/tools/projectpaths", "PathError.Reason"),
		invariants.Decl("internal/commandprogram", "ArgvError.Code"),
	},
	Check: func(r *invariants.Run) {
		reject := invariants.Identity{Pkg: operandModule + "internal/toolrejection", Name: "RejectInvalidArguments"}
		policyPkg := r.TypedPackage("internal/policycode")
		var operandCodeVal string
		if c, ok := policyPkg.Types.Scope().Lookup("CommandOperandInvalid").(*types.Const); ok && c.Val() != nil && c.Val().Kind() == constant.String {
			operandCodeVal = constant.StringVal(c.Val())
		}
		for _, pkg := range r.TypedPackages("internal") {
			syntax := pkg.Syntax()
			refusal := func(expr ast.Expr) (operand, bound bool) {
				u := ast.Unparen(expr)
				if sel, ok := u.(*ast.SelectorExpr); ok {
					if s, ok := pkg.Info.Selections[sel]; ok {
						return false, s.Obj().Name() == "Code" && isModuleType(s.Recv(), "internal/commandprogram", "ArgvError")
					}
					obj := pkg.Info.Uses[sel.Sel]
					if obj != nil && obj.Name() == "CommandOperandInvalid" && obj.Pkg() != nil && obj.Pkg().Path() == operandModule+"internal/policycode" {
						return true, false
					}
				}
				if tv, ok := pkg.Info.Types[u]; ok && tv.Value != nil && tv.Value.Kind() == constant.String && operandCodeVal != "" {
					if isModuleType(tv.Type, "internal/policycode", "Code") && constant.StringVal(tv.Value) == operandCodeVal {
						return true, false
					}
				}
				return false, false
			}
			nonEmptyReason := func(expr ast.Expr) bool {
				tv, ok := pkg.Info.Types[ast.Unparen(expr)]
				if ok && tv.Value != nil && tv.Value.Kind() == constant.String {
					return strings.TrimSpace(constant.StringVal(tv.Value)) != ""
				}
				return true
			}
			for i, f := range pkg.Files {
				if f.Rel == operandRefusals {
					continue
				}
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					lit, ok := n.(*ast.CompositeLit)
					if !ok {
						return true
					}
					rejected := isModuleType(pkg.Info.TypeOf(lit), "internal/toolrejection", "ToolReject")
					if !rejected && !isModuleType(pkg.Info.TypeOf(lit), "internal/tools/projectpaths", "PathError") {
						return true
					}
					var operand, bound, reason bool
					for _, element := range lit.Elts {
						field, ok := element.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						switch key, _ := field.Key.(*ast.Ident); {
						case key == nil:
						case key.Name == "Code":
							operand, bound = refusal(field.Value)
						case key.Name == "Reason":
							reason = nonEmptyReason(field.Value)
						}
					}
					if rejected && (operand || bound) || operand && !reason {
						r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "refuses an operand without a declared reason; use projectpaths.RefuseOperand, RefuseArguments or RefuseArgv, or give the PathError its Reason")
					}
					return true
				})
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						return
					}
					call := ref.Node.(*ast.CallExpr)
					if len(call.Args) == 0 {
						return
					}
					if operand, bound := refusal(call.Args[0]); operand || bound {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "refuses an operand without a declared reason; use projectpaths.RefuseOperand, RefuseArguments or RefuseArgv")
					}
				}, reject)
			}
		}
	},
}}

// isModuleType reports a named type of this module, or a pointer to it.
func isModuleType(t types.Type, pkg, name string) bool {
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		t = pointer.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Name() == name && named.Obj().Pkg().Path() == operandModule+pkg
}

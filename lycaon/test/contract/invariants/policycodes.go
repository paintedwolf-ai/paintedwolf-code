package invariants

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/internal/policycodeid"
)

const (
	policyCodePath      = "github.com/lycaon/lycaon/internal/policycode"
	policyCodeGenerated = "internal/policycode/codes.generated.go"
)

// PolicyCodeID resolves expr to the code identifier it names: a string
// literal, or a generated policycode variable or its String(), by the
// identifier its generated declaration holds.
func PolicyCodeID(r *Run, f *GoFile, expr ast.Expr) (string, bool) {
	if id, ok := LiteralString(expr); ok {
		return id, true
	}
	if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok && len(call.Args) == 0 {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "String" {
			expr = sel.X
		}
	}
	obj, ok := r.Qualified(f, ast.Unparen(expr))
	if !ok || obj.Pkg != policyCodePath {
		return "", false
	}
	id, ok := policyCodeIDs(r)[obj.Name]
	return id, ok
}

// policyCodeIDs maps each generated policycode variable to its identifier.
func policyCodeIDs(r *Run) map[string]string {
	return Part(r.Corpus, "policy-code-ids", func() (map[string]string, error) {
		return policycodeid.Declared(r.GoFile(policyCodeGenerated).Syntax()), nil
	})
}

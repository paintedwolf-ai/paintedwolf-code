package invariants

import (
	"go/ast"
)

const (
	policyCodePath      = "github.com/lycaon/lycaon/internal/policycode"
	policyCodeGenerated = "internal/policycode/codes.generated.go"
)

// PolicyCodeID resolves expr to the code identifier it names: a string
// literal, or a generated policycode variable or its String(), by the
// identifier its declaration passes to the constructor.
func (r *Run) PolicyCodeID(f *GoFile, expr ast.Expr) (string, bool) {
	if id, ok := StringLit(expr); ok {
		return id, true
	}
	if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok && len(call.Args) == 0 {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "String" {
			expr = sel.X
		}
	}
	pkg, name, ok := f.Qualified(ast.Unparen(expr))
	if !ok || pkg != policyCodePath {
		return "", false
	}
	id, ok := r.policyCodeIDs()[name]
	return id, ok
}

// policyCodeIDs maps each generated policycode variable to its identifier.
func (r *Run) policyCodeIDs() map[string]string {
	return Part(r.Corpus, "policy-code-ids", func() (map[string]string, error) {
		ids := map[string]string{}
		ast.Inspect(r.GoFile(policyCodeGenerated).Syntax(), func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range spec.Names {
				if i >= len(spec.Values) {
					break
				}
				if call, ok := spec.Values[i].(*ast.CallExpr); ok && len(call.Args) > 0 {
					if id, ok := StringLit(call.Args[0]); ok {
						ids[name.Name] = id
					}
				}
			}
			return false
		})
		return ids, nil
	})
}

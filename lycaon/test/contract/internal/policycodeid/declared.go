// Package policycodeid reads the code identifiers generated policycode
// variables hold, for invariants that resolve a named code in source.
package policycodeid

import (
	"go/ast"
	"go/token"
	"strconv"
)

// Declared maps each variable file declares as a policycode composite literal
// to the code identifier its first element holds.
func Declared(file *ast.File) map[string]string {
	ids := map[string]string{}
	if file == nil {
		return ids
	}
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if i >= len(spec.Values) {
				break
			}
			value, ok := spec.Values[i].(*ast.CompositeLit)
			if !ok || len(value.Elts) == 0 {
				continue
			}
			if lit, ok := value.Elts[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if id, err := strconv.Unquote(lit.Value); err == nil {
					ids[name.Name] = id
				}
			}
		}
		return false
	})
	return ids
}

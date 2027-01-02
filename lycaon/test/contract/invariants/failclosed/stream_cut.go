package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	secretMatchDir       = "internal/secretmatch"
	captureProjectionDir = "internal/captureprojection"
)

// streamScreeningSaysWhetherItWasCut requires each production literal of the
// screening options to set the policy, and each literal of the policy to set
// Cut: an unset Cut reads the end of a shortened output as its real end, which
// shows the first part of a secret that the cut split. The rule sees neither a
// zero value declared without a literal nor whether the stated value is right.
func streamScreeningSaysWhetherItWasCut(r *invariants.Run) {
	for _, required := range []struct{ dir, name, field string }{
		{secretMatchDir, "StreamPolicy", "Cut"},
		{captureProjectionDir, "StreamOptions", "Policy"},
	} {
		named, ok := r.TypedPackage(required.dir).Types.Scope().Lookup(required.name).(*types.TypeName)
		if !ok {
			r.Fatalf("%s.%s is not a type", required.dir, required.name)
		}
		if field, _, _ := types.LookupFieldOrMethod(named.Type(), false, named.Pkg(), required.field); field == nil {
			r.Fatalf("%s.%s has no field %s", required.dir, required.name, required.field)
		}
		literals := 0
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for i, file := range pkg.Syntax() {
				ast.Inspect(file, func(n ast.Node) bool {
					lit, ok := n.(*ast.CompositeLit)
					if !ok || !types.Identical(pkg.Info.TypeOf(lit), named.Type()) {
						return true
					}
					literals++
					if !setsField(lit, required.field) {
						r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: pkg.Files[i].Site(lit.Pos())}, "%s without %s; say whether the input stops where the output was cut", required.name, required.field)
					}
					return true
				})
			}
		}
		r.Expect(literals, required.name+" literals")
	}
}

// setsField reports whether lit sets field. One without keys sets every field.
func setsField(lit *ast.CompositeLit, field string) bool {
	for _, element := range lit.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if key, ok := pair.Key.(*ast.Ident); ok && key.Name == field {
			return true
		}
	}
	return false
}

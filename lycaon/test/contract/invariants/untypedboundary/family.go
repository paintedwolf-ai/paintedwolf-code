// Package untypedboundary holds the invariants for values crossing a boundary
// that accepts any value but reads only some Go types: a value of another type
// compiles, then fails or is misread where the boundary inspects it. Each
// boundary's accepted types come from the boundary's own declaration.
package untypedboundary

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

// Family is the untyped-boundary rule table.
var Family = invariants.Family{Name: "untyped-boundary", Invariants: []invariants.Invariant{
	{
		Name:    "sql-arguments-are-driver-values",
		Claim:   "Every SQL argument has a type that the database driver accepts, so a query cannot fail at run time on a value the compiler let through.",
		Anchors: []invariants.Anchor{invariants.Package("internal/db")},
		Check:   sqlArgumentsAreDriverValues,
	},
	{
		Name:    "oar-facts-have-evaluator-types",
		Claim:   "Every fact given to a rule has a type that the evaluator reads, so a rule never misreads it.",
		Anchors: []invariants.Anchor{invariants.Func("internal/oarcore", "coerce"), invariants.Package("internal/oar")},
		Check:   oarFactsHaveEvaluatorTypes,
	},
}}

// productionDirs are the module roots whose typed packages ship.
var productionDirs = []string{"internal", "cmd", "pkg"}

// funcSite is one function body of a typed package.
type funcSite struct {
	run  *invariants.Run
	file *invariants.GoFile
	pkg  *invariants.TypedPackage
	decl *ast.FuncDecl
	obj  *types.Func
}

// Data flow follows declared objects, including interface methods.
func (site funcSite) calledFunction(call *ast.CallExpr) *types.Func {
	if !site.run.ResolveCall(site.file, call).IsResolved() {
		return nil
	}
	fn, _ := typeutil.Callee(site.pkg.Info, call).(*types.Func)
	return fn
}

// functions returns every production function with a body, by object.
func functions(r *invariants.Run) map[*types.Func]funcSite {
	out := map[*types.Func]funcSite{}
	for _, pkg := range r.TypedPackages(productionDirs...) {
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				if obj, ok := pkg.Info.Defs[fn.Name].(*types.Func); ok {
					out[obj] = funcSite{run: r, file: pkg.Files[i], pkg: pkg, decl: fn, obj: obj}
				}
			}
		}
	}
	r.Expect(len(out), "production functions")
	return out
}

// origin returns the generic function a method or instance was declared as.
func origin(fn *types.Func) *types.Func {
	if fn == nil {
		return nil
	}
	return fn.Origin()
}

// isAny reports the empty interface.
func isAny(t types.Type) bool {
	iface, ok := t.Underlying().(*types.Interface)
	return ok && iface.Empty()
}

// variadicAny reports a signature whose final parameter is ...any.
func variadicAny(sig *types.Signature) bool {
	if !sig.Variadic() {
		return false
	}
	last := sig.Params().At(sig.Params().Len() - 1).Type().(*types.Slice)
	return isAny(last.Elem())
}

// paramObject returns the object an identifier argument names, or nil.
func paramObject(pkg *invariants.TypedPackage, expr ast.Expr) types.Object {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return nil
	}
	return pkg.Info.Uses[id]
}

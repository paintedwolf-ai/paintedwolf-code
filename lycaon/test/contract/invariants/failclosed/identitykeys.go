package failclosed

import (
	"go/ast"
	"go/constant"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const identityKeyDir = "internal/identitykey"

// Grant, approval, coalescing and ledger state is held under an identity key,
// and the key's type is what selects the constructors: every function that
// returns one builds it from identitykey.Of, its methods or another such
// function. Outside the identitykey package nothing converts a value to the
// key type or names a non-empty key constant, so no constructor can fall back
// to a shared bucket, and no call of Of discards the refusal of an empty part.
func identityKeysRefuseEmptyParts(r *invariants.Run) {
	keyPkg := r.TypedPackage(identityKeyDir)
	keyType, ok := keyPkg.Types.Scope().Lookup("Key").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.Key is not a type", identityKeyDir)
	}
	of, ok := keyPkg.Types.Scope().Lookup("Of").(*types.Func)
	if !ok {
		r.Fatalf("%s.Of is not a function", identityKeyDir)
	}
	isKey := func(t types.Type) bool {
		named, ok := types.Unalias(t).(*types.Named)
		return ok && named.Obj() == keyType
	}
	constructors := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if pkg.Types == keyPkg.Types {
			continue
		}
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
				if obj, ok := pkg.Info.Defs[fn.Name].(*types.Func); ok && returnsKey(obj, isKey) {
					constructors++
				}
				key := rel + ":" + fn.Name.Name
				ast.Inspect(fn, func(n ast.Node) bool {
					switch e := n.(type) {
					case *ast.CallExpr:
						if tv, ok := pkg.Info.Types[e.Fun]; ok && tv.IsType() && isKey(tv.Type) && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
							r.ReportAt(e.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(e.Pos())}, "%s converts a value to the identity key type; build it with identitykey.Of", fn.Name.Name)
						}
					case *ast.BasicLit, *ast.Ident, *ast.SelectorExpr:
						expr := n.(ast.Expr)
						if tv, ok := pkg.Info.Types[expr]; ok && tv.Value != nil && isKey(tv.Type) &&
							tv.Value.Kind() == constant.String && constant.StringVal(tv.Value) != "" && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
							r.ReportAt(expr.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(expr.Pos())}, "%s uses a constant identity key, which every principal would share", fn.Name.Name)
						}
					case *ast.AssignStmt:
						if len(e.Rhs) == 1 && len(e.Lhs) == 2 {
							if call, ok := ast.Unparen(e.Rhs[0]).(*ast.CallExpr); ok && typeutil.Callee(pkg.Info, call) == of {
								if id, ok := e.Lhs[1].(*ast.Ident); ok && id.Name == "_" && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
									r.ReportAt(e.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(e.Pos())}, "%s discards identitykey.Of's refusal of an empty part", fn.Name.Name)
								}
							}
						}
					}
					return true
				})
			}
		}
	}
	r.Expect(constructors, "functions that return an identity key")
}

func returnsKey(fn *types.Func, isKey func(types.Type) bool) bool {
	results := fn.Signature().Results()
	for i := range results.Len() {
		if isKey(results.At(i).Type()) {
			return true
		}
	}
	return false
}

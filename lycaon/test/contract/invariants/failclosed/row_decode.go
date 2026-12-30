package failclosed

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const dbDir = "internal/db"

// Whoever reads a stored row may not discard the error of decoding its columns.
// Silently ignoring a decode error turns a damaged row into an empty or zero
// value, which downstream code can mistake for absence or tick off as handled.
func storedRowReadersKeepDecodeErrors(r *invariants.Run) {
	dbPkg := r.TypedPackage(dbDir)
	dbDecoders := map[*types.Func]bool{}
	for _, name := range []string{"UnmarshalJSON", "ParseTime", "TimePtrFromNull"} {
		fn, ok := dbPkg.Types.Scope().Lookup(name).(*types.Func)
		if !ok {
			r.Fatalf("%s.%s is not a function", dbDir, name)
		}
		dbDecoders[fn] = true
	}

	checked := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if pkg.Types == dbPkg.Types {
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
				key := rel + ":" + fn.Name.Name
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch s := n.(type) {
					case *ast.ExprStmt:
						if call, ok := ast.Unparen(s.X).(*ast.CallExpr); ok && isStoredRowDecodeCall(pkg.Info, dbPkg.Types, dbDecoders, call) {
							checked++
							if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
								r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s discards the decode error from %s", fn.Name.Name, invariants.CalleeName(call))
							}
						}
					case *ast.AssignStmt:
						if len(s.Rhs) == 1 {
							if call, ok := ast.Unparen(s.Rhs[0]).(*ast.CallExpr); ok && isStoredRowDecodeCall(pkg.Info, dbPkg.Types, dbDecoders, call) {
								checked++
								if errBlank(s.Lhs) && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
									r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s discards the decode error from %s", fn.Name.Name, invariants.CalleeName(call))
								}
							}
						}
					case *ast.IfStmt:
						if s.Else != nil {
							return true
						}
						if call, errName, ok := initRowDecodeCall(pkg.Info, dbPkg.Types, dbDecoders, s.Init); ok {
							if errName != "" && condChecksIdentEqNil(s.Cond, errName) {
								if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
									r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s ignores a non-nil decode error from %s (only handles err == nil)", fn.Name.Name, invariants.CalleeName(call))
								}
							}
						}
						if call := condRowDecodeEqNil(pkg.Info, dbPkg.Types, dbDecoders, s.Cond); call != nil {
							checked++
							if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
								r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s ignores a non-nil decode error from %s (only handles == nil)", fn.Name.Name, invariants.CalleeName(call))
							}
						}
					}
					return true
				})
			}
		}
	}
	r.Expect(checked, "stored-row decode calls")
}

func isStoredRowDecodeCall(info *types.Info, dbPkg *types.Package, dbDecoders map[*types.Func]bool, call *ast.CallExpr) bool {
	callee, ok := typeutil.Callee(info, call).(*types.Func)
	if !ok || callee == nil {
		return false
	}
	if dbDecoders[callee] {
		return true
	}
	if callee.Pkg() != nil && callee.Pkg().Path() == "encoding/json" && callee.Name() == "Unmarshal" && len(call.Args) >= 1 {
		return exprUsesDBStructField(info, dbPkg, call.Args[0])
	}
	return false
}

func exprUsesDBStructField(info *types.Info, dbPkg *types.Package, expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		t := info.TypeOf(sel.X)
		if t == nil {
			return true
		}
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		named, ok := types.Unalias(t).(*types.Named)
		if !ok || named.Obj() == nil || named.Obj().Pkg() != dbPkg {
			return true
		}
		if _, isStruct := named.Underlying().(*types.Struct); isStruct {
			found = true
			return false
		}
		return true
	})
	return found
}

func errBlank(lhs []ast.Expr) bool {
	if len(lhs) == 0 {
		return false
	}
	id, ok := lhs[len(lhs)-1].(*ast.Ident)
	return ok && id.Name == "_"
}

func initRowDecodeCall(info *types.Info, dbPkg *types.Package, dbDecoders map[*types.Func]bool, init ast.Stmt) (*ast.CallExpr, string, bool) {
	assign, ok := init.(*ast.AssignStmt)
	if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
		return nil, "", false
	}
	call, ok := ast.Unparen(assign.Rhs[0]).(*ast.CallExpr)
	if !ok || !isStoredRowDecodeCall(info, dbPkg, dbDecoders, call) {
		return nil, "", false
	}
	id, ok := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)
	if !ok || id.Name == "_" {
		return call, "", true
	}
	return call, id.Name, true
}

func condChecksIdentEqNil(cond ast.Expr, name string) bool {
	e, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok {
		return false
	}
	if e.Op == token.LAND {
		return condChecksIdentEqNil(e.X, name) || condChecksIdentEqNil(e.Y, name)
	}
	if e.Op == token.EQL {
		return (isIdent(e.X, name) && isIdent(e.Y, "nil")) || (isIdent(e.Y, name) && isIdent(e.X, "nil"))
	}
	return false
}

func condRowDecodeEqNil(info *types.Info, dbPkg *types.Package, dbDecoders map[*types.Func]bool, cond ast.Expr) *ast.CallExpr {
	e, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok {
		return nil
	}
	if e.Op == token.LAND {
		if c := condRowDecodeEqNil(info, dbPkg, dbDecoders, e.X); c != nil {
			return c
		}
		return condRowDecodeEqNil(info, dbPkg, dbDecoders, e.Y)
	}
	if e.Op == token.EQL {
		if call, ok := ast.Unparen(e.X).(*ast.CallExpr); ok && isIdent(e.Y, "nil") && isStoredRowDecodeCall(info, dbPkg, dbDecoders, call) {
			return call
		}
		if call, ok := ast.Unparen(e.Y).(*ast.CallExpr); ok && isIdent(e.X, "nil") && isStoredRowDecodeCall(info, dbPkg, dbDecoders, call) {
			return call
		}
	}
	return nil
}

func isIdent(expr ast.Expr, name string) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == name
}

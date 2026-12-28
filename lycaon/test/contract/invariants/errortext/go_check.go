package errortext

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

var errorInterface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

var forbiddenStringMatchers = map[string]bool{
	"Contains":  true,
	"HasPrefix": true,
	"HasSuffix": true,
	"EqualFold": true,
}

var normalizingStringFuncs = map[string]bool{
	"ToLower":   true,
	"ToUpper":   true,
	"TrimSpace": true,
}

// checkGoErrorText reports any function where a value from err.Error() flows
// directly (or through a same-function assignment) into ==, !=, switch, or
// strings.Contains/HasPrefix/HasSuffix/EqualFold.
func checkGoErrorText(r *invariants.Run) {
	pkgs := r.TypedPackages(invariants.Source...)
	r.Expect(len(pkgs), "typed Go source packages")
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			if f.IsTest {
				continue
			}
			for _, decl := range f.Syntax().Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				inspectFuncBody(r, pkg, f, invariants.FuncName(fn), fn.Body)
			}
		}
	}
}

func inspectFuncBody(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, funcName string, body *ast.BlockStmt) {
	tainted := collectTaintedVars(pkg, body)
	reported := map[token.Pos]bool{}
	report := func(pos token.Pos, detail string) {
		if reported[pos] {
			return
		}
		reported[pos] = true
		key := "lycaon/" + f.Rel + ":" + funcName
		if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
			return
		}
		r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "%s branches on error text via %s", key, detail)
	}

	ast.Inspect(body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok && lit.Body != body {
			inspectFuncBody(r, pkg, f, funcName+"$func", lit.Body)
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op != token.EQL && node.Op != token.NEQ {
				return true
			}
			if isEmptyStringLit(node.X) || isEmptyStringLit(node.Y) {
				return true
			}
			if isErrorTextExpr(pkg, node.X, tainted) || isErrorTextExpr(pkg, node.Y, tainted) {
				report(node.Pos(), node.Op.String())
			}
		case *ast.SwitchStmt:
			if node.Tag != nil && isErrorTextExpr(pkg, node.Tag, tainted) {
				report(node.Tag.Pos(), "switch")
				return true
			}
			if node.Tag == nil {
				return true
			}
			for _, stmt := range node.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range cc.List {
					if isErrorTextExpr(pkg, expr, tainted) {
						report(expr.Pos(), "switch case")
					}
				}
			}
		case *ast.CallExpr:
			res := r.ResolveCall(f, node)
			if !res.IsResolved() || res.Object.Pkg != "strings" || !forbiddenStringMatchers[res.Object.Name] {
				return true
			}
			for _, arg := range node.Args {
				if isErrorTextExpr(pkg, arg, tainted) {
					report(node.Pos(), "strings."+res.Object.Name)
					break
				}
			}
		}
		return true
	})
}

func collectTaintedVars(pkg *invariants.TypedPackage, body *ast.BlockStmt) map[types.Object]bool {
	tainted := map[types.Object]bool{}
	changed := true
	for changed {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			if lit, ok := n.(*ast.FuncLit); ok && lit.Body != body {
				return false
			}
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if len(stmt.Lhs) != len(stmt.Rhs) {
					return true
				}
				for i, rhs := range stmt.Rhs {
					if !isErrorTextExpr(pkg, rhs, tainted) {
						continue
					}
					if obj := identObject(pkg, stmt.Lhs[i]); obj != nil && !tainted[obj] {
						tainted[obj] = true
						changed = true
					}
				}
			case *ast.ValueSpec:
				if len(stmt.Names) != len(stmt.Values) {
					return true
				}
				for i, val := range stmt.Values {
					if !isErrorTextExpr(pkg, val, tainted) {
						continue
					}
					if obj := pkg.Info.Defs[stmt.Names[i]]; obj != nil && !tainted[obj] {
						tainted[obj] = true
						changed = true
					}
				}
			}
			return true
		})
	}
	return tainted
}

func isErrorTextExpr(pkg *invariants.TypedPackage, expr ast.Expr, tainted map[types.Object]bool) bool {
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := pkg.Info.Uses[e]; obj != nil {
			return tainted[obj]
		}
		return false
	case *ast.CallExpr:
		if isErrorMethodCall(pkg, e) {
			return true
		}
		fn, _ := typeutil.Callee(pkg.Info, e).(*types.Func)
		if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && normalizingStringFuncs[fn.Name()] && len(e.Args) == 1 {
			return isErrorTextExpr(pkg, e.Args[0], tainted)
		}
		return false
	default:
		return false
	}
}

func isErrorMethodCall(pkg *invariants.TypedPackage, call *ast.CallExpr) bool {
	if len(call.Args) != 0 {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Error" {
		return false
	}
	tv, ok := pkg.Info.Types[sel.X]
	if !ok || tv.Type == nil {
		return false
	}
	if types.Implements(tv.Type, errorInterface) {
		return true
	}
	return types.Implements(types.NewPointer(tv.Type), errorInterface)
}

func identObject(pkg *invariants.TypedPackage, expr ast.Expr) types.Object {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	if obj := pkg.Info.Defs[id]; obj != nil {
		return obj
	}
	return pkg.Info.Uses[id]
}

func isEmptyStringLit(expr ast.Expr) bool {
	s, ok := invariants.LiteralString(expr)
	return ok && strings.TrimSpace(s) == ""
}

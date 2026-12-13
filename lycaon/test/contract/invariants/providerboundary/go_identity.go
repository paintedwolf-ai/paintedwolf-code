package providerboundary

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var identityFieldNames = map[string]bool{
	"Model":        true,
	"ModelID":      true,
	"ModelName":    true,
	"ProviderID":   true,
	"ProviderKind": true,
}

var identityParamNames = map[string]bool{
	"model":        true,
	"modelID":      true,
	"modelId":      true,
	"modelName":    true,
	"providerID":   true,
	"providerId":   true,
	"providerKind": true,
}

var stringMatchFuncs = map[string]bool{
	"Contains":    true,
	"ContainsAny": true,
	"HasPrefix":   true,
	"HasSuffix":   true,
	"EqualFold":   true,
	"Index":       true,
	"LastIndex":   true,
	"CutPrefix":   true,
	"CutSuffix":   true,
	"Compare":     true,
}

var stringNormalizeFuncs = map[string]bool{
	"TrimSpace":  true,
	"ToLower":    true,
	"ToUpper":    true,
	"TrimPrefix": true,
	"TrimSuffix": true,
	"Trim":       true,
}

func checkGoIdentityReads(r *invariants.Run) {
	pkgs := r.TypedPackages(invariants.Source...)
	checkedFiles := 0
	for _, pkg := range pkgs {
		if len(pkg.Files) == 0 || invariants.Under(pkg.Files[0], adapterPkgPrefix) {
			continue
		}
		for i, f := range pkg.Files {
			if f.IsTest || invariants.Under(f, adapterPkgPrefix) {
				continue
			}
			checkedFiles++
			inspectFileIdentityReads(r, pkg, f, pkg.Syntax()[i])
		}
	}
	r.Expect(checkedFiles, "non-adapter production Go files")
}

func inspectFileIdentityReads(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, file *ast.File) {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		tainted, mapLits := collectFuncState(pkg.Info, fn)
		inspectFuncIdentityChecks(r, pkg, f, fn.Body, tainted, mapLits)
	}
}

func collectFuncState(info *types.Info, fn *ast.FuncDecl) (map[types.Object]string, map[types.Object]*ast.CompositeLit) {
	tainted := map[types.Object]string{}
	mapLits := map[types.Object]*ast.CompositeLit{}
	if fn.Type != nil && fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				if obj := info.Defs[name]; obj != nil && isStringLike(obj.Type()) && identityParamNames[name.Name] {
					tainted[obj] = name.Name
				}
			}
		}
	}
	for range 3 {
		changed := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range stmt.Lhs {
					if i >= len(stmt.Rhs) {
						continue
					}
					if lit, ok := ast.Unparen(stmt.Rhs[i]).(*ast.CompositeLit); ok {
						recordMapLit(info, lhs, lit, mapLits)
					}
					if src, ok := identityExprLabel(info, stmt.Rhs[i], tainted); ok {
						if markIdentTainted(info, lhs, src, tainted) {
							changed = true
						}
					}
				}
			case *ast.ValueSpec:
				for i, name := range stmt.Names {
					if i >= len(stmt.Values) {
						continue
					}
					if lit, ok := ast.Unparen(stmt.Values[i]).(*ast.CompositeLit); ok {
						if obj := info.Defs[name]; obj != nil {
							mapLits[obj] = lit
						}
					}
					if src, ok := identityExprLabel(info, stmt.Values[i], tainted); ok {
						if obj := info.Defs[name]; obj != nil && tainted[obj] == "" {
							tainted[obj] = src
							changed = true
						}
					}
				}
			}
			return true
		})
		if !changed {
			break
		}
	}
	return tainted, mapLits
}

func recordMapLit(info *types.Info, expr ast.Expr, lit *ast.CompositeLit, out map[types.Object]*ast.CompositeLit) {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name == "_" {
		return
	}
	obj := info.Defs[id]
	if obj == nil {
		obj = info.Uses[id]
	}
	if obj != nil {
		out[obj] = lit
	}
}

func markIdentTainted(info *types.Info, expr ast.Expr, src string, tainted map[types.Object]string) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name == "_" {
		return false
	}
	obj := info.Defs[id]
	if obj == nil {
		obj = info.Uses[id]
	}
	if obj == nil || tainted[obj] != "" {
		return false
	}
	tainted[obj] = src
	return true
}

func inspectFuncIdentityChecks(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, body *ast.BlockStmt, tainted map[types.Object]string, mapLits map[types.Object]*ast.CompositeLit) {
	info := pkg.Info
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			checkBinaryIdentity(r, info, f, node, tainted)
		case *ast.SwitchStmt:
			checkSwitchIdentity(r, info, f, node, tainted)
		case *ast.CallExpr:
			checkStringsCallIdentity(r, pkg, f, node, tainted)
		case *ast.IndexExpr:
			checkMapLiteralIdentity(r, info, f, node, tainted, mapLits)
		}
		return true
	})
}

func checkBinaryIdentity(r *invariants.Run, info *types.Info, f *invariants.GoFile, expr *ast.BinaryExpr, tainted map[types.Object]string) {
	if expr.Op != token.EQL && expr.Op != token.NEQ {
		return
	}
	if src, ok := identityExprLabel(info, expr.X, tainted); ok {
		if lit, ok := nonEmptyConstString(info, expr.Y); ok {
			reportIdentityViolation(r, f, expr.Pos(), "%s compared against literal %q", src, lit)
		}
		return
	}
	if src, ok := identityExprLabel(info, expr.Y, tainted); ok {
		if lit, ok := nonEmptyConstString(info, expr.X); ok {
			reportIdentityViolation(r, f, expr.Pos(), "%s compared against literal %q", src, lit)
		}
	}
}

func checkSwitchIdentity(r *invariants.Run, info *types.Info, f *invariants.GoFile, stmt *ast.SwitchStmt, tainted map[types.Object]string) {
	if stmt.Tag == nil {
		return
	}
	src, ok := identityExprLabel(info, stmt.Tag, tainted)
	if !ok {
		return
	}
	for _, item := range stmt.Body.List {
		clause, ok := item.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, cond := range clause.List {
			if lit, ok := nonEmptyConstString(info, cond); ok {
				reportIdentityViolation(r, f, cond.Pos(), "switch on %s matches literal %q", src, lit)
				return
			}
		}
	}
}

func checkStringsCallIdentity(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, call *ast.CallExpr, tainted map[types.Object]string) {
	callee := pkg.Callee(call)
	if callee == nil || callee.Pkg() == nil || callee.Pkg().Path() != "strings" {
		return
	}
	if !stringMatchFuncs[callee.Name()] || len(call.Args) < 2 {
		return
	}
	src0, ok0 := identityExprLabel(pkg.Info, call.Args[0], tainted)
	src1, ok1 := identityExprLabel(pkg.Info, call.Args[1], tainted)
	if !ok0 && !ok1 {
		return
	}
	if ok0 {
		if lit, ok := nonEmptyConstString(pkg.Info, call.Args[1]); ok {
			reportIdentityViolation(r, f, call.Pos(), "strings.%s matches %s against %q", callee.Name(), src0, lit)
			return
		}
		if callee.Name() == "Contains" || callee.Name() == "HasPrefix" || callee.Name() == "HasSuffix" || callee.Name() == "EqualFold" {
			reportIdentityViolation(r, f, call.Pos(), "strings.%s matches %s against dynamic pattern", callee.Name(), src0)
		}
		return
	}
	if lit, ok := nonEmptyConstString(pkg.Info, call.Args[0]); ok {
		reportIdentityViolation(r, f, call.Pos(), "strings.%s matches %s against %q", callee.Name(), src1, lit)
	}
}

func checkMapLiteralIdentity(r *invariants.Run, info *types.Info, f *invariants.GoFile, idx *ast.IndexExpr, tainted map[types.Object]string, mapLits map[types.Object]*ast.CompositeLit) {
	src, ok := identityExprLabel(info, idx.Index, tainted)
	if !ok {
		return
	}
	lit, ok := ast.Unparen(idx.X).(*ast.CompositeLit)
	if !ok {
		if id, isID := ast.Unparen(idx.X).(*ast.Ident); isID {
			if obj := info.Uses[id]; obj != nil {
				lit = mapLits[obj]
			}
		}
	}
	if lit == nil {
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := nonEmptyConstString(info, kv.Key); ok {
			reportIdentityViolation(r, f, idx.Pos(), "%s indexes map literal containing key %q", src, key)
			return
		}
	}
}

func reportIdentityViolation(r *invariants.Run, f *invariants.GoFile, pos token.Pos, format string, args ...any) {
	if r.Exempt(f.Site(pos)) {
		return
	}
	r.ReportAt(pos, format, args...)
}

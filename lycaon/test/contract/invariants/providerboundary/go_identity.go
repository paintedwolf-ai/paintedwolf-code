package providerboundary

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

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
		tainted := collectTaintedVars(pkg.Info, fn)
		inspectFuncIdentityChecks(r, pkg, f, fn.Body, tainted)
	}
}

func collectTaintedVars(info *types.Info, fn *ast.FuncDecl) map[types.Object]string {
	tainted := map[types.Object]string{}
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
	return tainted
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

func inspectFuncIdentityChecks(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, body *ast.BlockStmt, tainted map[types.Object]string) {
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
			checkMapLiteralIdentity(r, info, f, node, tainted)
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

func checkMapLiteralIdentity(r *invariants.Run, info *types.Info, f *invariants.GoFile, idx *ast.IndexExpr, tainted map[types.Object]string) {
	src, ok := identityExprLabel(info, idx.Index, tainted)
	if !ok {
		return
	}
	lit, ok := ast.Unparen(idx.X).(*ast.CompositeLit)
	if !ok {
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

func identityExprLabel(info *types.Info, expr ast.Expr, tainted map[types.Object]string) (string, bool) {
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := info.Uses[e]; obj != nil {
			if src := tainted[obj]; src != "" {
				return src, true
			}
		}
	case *ast.SelectorExpr:
		return selectorIdentityLabel(info, e)
	case *ast.CallExpr:
		return callIdentityLabel(info, e, tainted)
	}
	return "", false
}

func selectorIdentityLabel(info *types.Info, sel *ast.SelectorExpr) (string, bool) {
	name := sel.Sel.Name
	t := info.TypeOf(sel)
	if !isStringLike(t) {
		return "", false
	}
	if identityFieldNames[name] {
		return name, true
	}
	if name == "Kind" && isProviderTypedExpr(info, sel.X) && isProviderKindType(t) {
		return "Provider.Kind", true
	}
	return "", false
}

func callIdentityLabel(info *types.Info, call *ast.CallExpr, tainted map[types.Object]string) (string, bool) {
	if len(call.Args) >= 1 {
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if fn, ok := info.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && stringNormalizeFuncs[fn.Name()] {
				return identityExprLabel(info, call.Args[0], tainted)
			}
		}
		if tv, ok := info.Types[call.Fun]; ok && tv.IsType() && isStringLike(tv.Type) {
			return identityExprLabel(info, call.Args[0], tainted)
		}
	}
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		t := info.TypeOf(call)
		if _, isMethod := info.Selections[sel]; isMethod && isStringLike(t) {
			name := sel.Sel.Name
			if identityFieldNames[name] {
				return name + "()", true
			}
			if name == "Kind" && isProviderTypedExpr(info, sel.X) && isProviderKindType(t) {
				return "Provider.Kind()", true
			}
		}
	}
	return "", false
}

func isProviderKindType(t types.Type) bool {
	if t == nil {
		return false
	}
	if basic, ok := t.(*types.Basic); ok {
		return basic.Info()&types.IsString != 0
	}
	if named, ok := t.(*types.Named); ok {
		return strings.Contains(strings.ToLower(named.Obj().Name()), "providerkind")
	}
	return false
}

func isProviderTypedExpr(info *types.Info, expr ast.Expr) bool {
	t := info.TypeOf(expr)
	if t == nil {
		return false
	}
	for {
		ptr, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	typeName := strings.ToLower(named.Obj().Name())
	if strings.Contains(typeName, "provider") {
		return true
	}
	pkg := named.Obj().Pkg()
	if pkg == nil {
		return false
	}
	pkgPath := pkg.Path()
	if strings.Contains(pkgPath, "/internal/llm") {
		return typeName == "catalogentry" || typeName == "entry" || typeName == "spec" || typeName == "profile"
	}
	return false
}

func isStringLike(t types.Type) bool {
	if t == nil {
		return false
	}
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Info()&types.IsString != 0
}

func nonEmptyConstString(info *types.Info, expr ast.Expr) (string, bool) {
	if value, ok := invariants.StringLit(expr); ok {
		return value, value != ""
	}
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	value := constant.StringVal(tv.Value)
	return value, value != ""
}

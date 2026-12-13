package providerboundary

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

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

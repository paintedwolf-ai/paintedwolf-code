package providerboundary

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

var identityFieldNames = map[string]bool{
	"Model":        true,
	"ModelID":      true,
	"ModelName":    true,
	"ProviderID":   true,
	"ProviderKind": true,
}

var stringNormalizeFuncs = map[string]bool{
	"TrimSpace":  true,
	"ToLower":    true,
	"ToUpper":    true,
	"TrimPrefix": true,
	"TrimSuffix": true,
	"Trim":       true,
}

func identityExprLabel(pkg *invariants.TypedPackage, expr ast.Expr, tainted map[types.Object]string, flow *identityFlow) (string, bool) {
	info := pkg.Info
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.Ident:
		if obj := info.Uses[e]; obj != nil {
			if src := tainted[obj]; src != "" {
				return src, true
			}
		}
	case *ast.SelectorExpr:
		if src, ok := selectorIdentityLabel(info, e); ok {
			return src, true
		}
	case *ast.CallExpr:
		if src, ok := callIdentityLabel(pkg, e, tainted, flow); ok {
			return src, true
		}
	}
	if label, ok := identityTypeLabel(info.TypeOf(expr)); ok {
		return label, true
	}
	return "", false
}

func selectorIdentityLabel(info *types.Info, sel *ast.SelectorExpr) (string, bool) {
	name := sel.Sel.Name
	t := info.TypeOf(sel)
	if !isStringLike(t) || isWebResearchType(t) {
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

func isWebResearchType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.(type) {
	case *types.Alias:
		return isWebResearchObj(u.Obj())
	case *types.Named:
		return isWebResearchObj(u.Obj())
	}
	return false
}

func callIdentityLabel(pkg *invariants.TypedPackage, call *ast.CallExpr, tainted map[types.Object]string, flow *identityFlow) (string, bool) {
	info := pkg.Info
	if len(call.Args) >= 1 {
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if fn, ok := info.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && stringNormalizeFuncs[fn.Name()] {
				return identityExprLabel(pkg, call.Args[0], tainted, flow)
			}
		}
		if tv, ok := info.Types[call.Fun]; ok && tv.IsType() && isStringLike(tv.Type) {
			return identityExprLabel(pkg, call.Args[0], tainted, flow)
		}
	}
	if callee, _ := typeutil.Callee(pkg.Info, call).(*types.Func); callee != nil && flow != nil {
		if pIdx, ok := flow.passthroughParam[callee]; ok {
			if pIdx < len(call.Args) {
				return identityExprLabel(pkg, call.Args[pIdx], tainted, flow)
			}
			return "", false
		}
		if src := flow.returnSources[callee]; src != "" {
			return src, true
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

// identityTypeLabel checks named types and type aliases (preserving alias names
// before unaliasing) for declared model or provider identity string types.
func identityTypeLabel(t types.Type) (string, bool) {
	if !isStringLike(t) {
		return "", false
	}
	for cur := t; cur != nil; {
		switch u := cur.(type) {
		case *types.Alias:
			if isWebResearchObj(u.Obj()) {
				return "", false
			}
			if name := u.Obj().Name(); isIdentityTypeName(name) {
				return name, true
			}
			cur = u.Rhs()
		case *types.Named:
			if isWebResearchObj(u.Obj()) {
				return "", false
			}
			if name := u.Obj().Name(); isIdentityTypeName(name) {
				return name, true
			}
			return "", false
		default:
			return "", false
		}
	}
	return "", false
}

func isWebResearchObj(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && strings.Contains(obj.Pkg().Path(), "/internal/webresearch")
}

func isIdentityTypeName(name string) bool {
	lower := strings.ToLower(name)
	return lower == "providerkind" ||
		lower == "providerid" ||
		lower == "modelid" ||
		lower == "modelname" ||
		strings.HasSuffix(lower, "providerkind") ||
		strings.HasSuffix(lower, "providerkindalias") ||
		strings.HasSuffix(lower, "modelid") ||
		strings.HasSuffix(lower, "providerid")
}

func isProviderKindType(t types.Type) bool {
	if t == nil {
		return false
	}
	if alias, ok := t.(*types.Alias); ok {
		if strings.Contains(strings.ToLower(alias.Obj().Name()), "providerkind") {
			return isStringLike(t)
		}
		t = types.Unalias(t)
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
		t = types.Unalias(t)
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
	if value, ok := invariants.LiteralString(expr); ok {
		return value, value != ""
	}
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	value := constant.StringVal(tv.Value)
	return value, value != ""
}

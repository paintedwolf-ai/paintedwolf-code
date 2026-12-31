package providerboundary

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

type funcUnit struct {
	pkg  *invariants.TypedPackage
	file *invariants.GoFile
	decl *ast.FuncDecl
	obj  *types.Func
}

type identityFlow struct {
	module           string
	paramSources     map[*types.Func]map[int]string
	returnSources    map[*types.Func]string
	passthroughParam map[*types.Func]int
}

func buildIdentityFlow(module string, units []funcUnit) *identityFlow {
	flow := &identityFlow{
		module:           module,
		paramSources:     map[*types.Func]map[int]string{},
		returnSources:    map[*types.Func]string{},
		passthroughParam: map[*types.Func]int{},
	}
	for _, u := range units {
		if u.obj != nil {
			seedTypedParams(u.pkg.Info, u.decl, u.obj, flow)
			detectPassthroughParam(u.pkg.Info, u.decl, u.obj, flow)
		}
	}
	for {
		changed := false
		for _, u := range units {
			tainted, _ := collectFuncState(u.pkg, u.decl, u.obj, flow)
			if propagateUnitFlow(u, tainted, flow) {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return flow
}

func seedTypedParams(info *types.Info, fn *ast.FuncDecl, obj *types.Func, flow *identityFlow) {
	if fn.Type == nil || fn.Type.Params == nil {
		return
	}
	paramIdx := 0
	for _, field := range fn.Type.Params.List {
		if len(field.Names) == 0 {
			if label, ok := identityTypeLabel(info.TypeOf(field.Type)); ok {
				flow.addParam(obj, paramIdx, label)
			}
			paramIdx++
			continue
		}
		for _, name := range field.Names {
			if v := info.Defs[name]; v != nil {
				if label, ok := identityTypeLabel(v.Type()); ok {
					flow.addParam(obj, paramIdx, label)
				}
			}
			paramIdx++
		}
	}
}

func (f *identityFlow) addParam(fn *types.Func, idx int, src string) bool {
	if fn == nil || src == "" {
		return false
	}
	params := f.paramSources[fn]
	if params == nil {
		params = map[int]string{}
		f.paramSources[fn] = params
	}
	if params[idx] != "" {
		return false
	}
	params[idx] = src
	return true
}

func (f *identityFlow) addReturn(fn *types.Func, src string) bool {
	if fn == nil || src == "" || f.returnSources[fn] != "" {
		return false
	}
	f.returnSources[fn] = src
	// Once a non-passthrough return path yields a provider identity, any call
	// site can receive that identity regardless of the argument passed in.
	delete(f.passthroughParam, fn)
	return true
}

func stringParamIndices(info *types.Info, fn *ast.FuncDecl) map[types.Object]int {
	if fn == nil || fn.Type == nil || fn.Type.Params == nil {
		return nil
	}
	paramIndexByObj := map[types.Object]int{}
	idx := 0
	for _, field := range fn.Type.Params.List {
		if len(field.Names) == 0 {
			idx++
			continue
		}
		for _, name := range field.Names {
			if p := info.Defs[name]; p != nil && isStringLike(p.Type()) {
				paramIndexByObj[p] = idx
			}
			idx++
		}
	}
	return paramIndexByObj
}

// detectPassthroughParam records functions that return one of their own string
// parameters (such as formatting or default-fallback helpers) so taint flows
// context-sensitively per call site instead of leaking across unrelated callers.
func detectPassthroughParam(info *types.Info, fn *ast.FuncDecl, obj *types.Func, flow *identityFlow) {
	if fn.Body == nil {
		return
	}
	paramIndexByObj := stringParamIndices(info, fn)
	if len(paramIndexByObj) == 0 {
		return
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || len(ret.Results) == 0 {
			return true
		}
		if pIdx, ok := returnedParamIndex(info, ret.Results[0], paramIndexByObj); ok {
			flow.passthroughParam[obj] = pIdx
			return false
		}
		return true
	})
}

func returnedParamIndex(info *types.Info, expr ast.Expr, params map[types.Object]int) (int, bool) {
	expr = ast.Unparen(expr)
	switch e := expr.(type) {
	case *ast.Ident:
		if pObj := info.Uses[e]; pObj != nil {
			if idx, ok := params[pObj]; ok {
				return idx, true
			}
		}
	case *ast.CallExpr:
		if len(e.Args) >= 1 {
			if sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok {
				if fn, ok := info.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && stringNormalizeFuncs[fn.Name()] {
					return returnedParamIndex(info, e.Args[0], params)
				}
			}
		}
	}
	return 0, false
}

func propagateUnitFlow(u funcUnit, tainted map[types.Object]string, flow *identityFlow) bool {
	changed := false
	paramIndexByObj := stringParamIndices(u.pkg.Info, u.decl)
	// Track parameters assigned an independent identity source inside this
	// function so returning that parameter still records the independent source.
	reassignedParams := map[types.Object]string{}
	ast.Inspect(u.decl.Body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range assign.Lhs {
			if i >= len(assign.Rhs) {
				continue
			}
			id, ok := ast.Unparen(lhs).(*ast.Ident)
			if !ok {
				continue
			}
			pObj := u.pkg.Info.Uses[id]
			if _, isParam := paramIndexByObj[pObj]; !isParam {
				continue
			}
			if src, ok := identityExprLabel(u.pkg, assign.Rhs[i], tainted, flow); ok {
				if _, already := reassignedParams[pObj]; !already {
					reassignedParams[pObj] = src
				}
			}
		}
		return true
	})
	var walk func(node ast.Node, inClosure bool)
	walk = func(node ast.Node, inClosure bool) {
		if node == nil {
			return
		}
		ast.Inspect(node, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			if n != node {
				if lit, ok := n.(*ast.FuncLit); ok {
					walk(lit.Body, true)
					return false
				}
			}
			switch node := n.(type) {
			case *ast.CallExpr:
				callee, _ := typeutil.Callee(u.pkg.Info, node).(*types.Func)
				if !isLocalNonAdapterFunc(callee, flow.module) {
					return true
				}
				sig, _ := callee.Type().(*types.Signature)
				if sig == nil {
					return true
				}
				nParams := sig.Params().Len()
				for i, arg := range node.Args {
					src, ok := identityExprLabel(u.pkg, arg, tainted, flow)
					if !ok {
						continue
					}
					paramIdx := i
					if sig.Variadic() && paramIdx >= nParams {
						paramIdx = nParams - 1
					}
					if paramIdx >= 0 && paramIdx < nParams && isStringLike(sig.Params().At(paramIdx).Type()) {
						if flow.addParam(callee, paramIdx, src) {
							changed = true
						}
					}
				}
			case *ast.ReturnStmt:
				if inClosure || u.obj == nil || len(node.Results) == 0 {
					return true
				}
				if pIdx, isPassthrough := flow.passthroughParam[u.obj]; isPassthrough {
					if retIdx, ok := returnedParamIndex(u.pkg.Info, node.Results[0], paramIndexByObj); ok && retIdx == pIdx {
						// Only treat as pure passthrough when the parameter was not
						// reassigned an independent identity source inside this function.
						var reassignedSrc string
						for pObj, idx := range paramIndexByObj {
							if idx == pIdx && reassignedParams[pObj] != "" {
								reassignedSrc = reassignedParams[pObj]
								break
							}
						}
						if reassignedSrc != "" {
							if flow.addReturn(u.obj, reassignedSrc) {
								changed = true
							}
						}
						return true
					}
				}
				if src, ok := identityExprLabel(u.pkg, node.Results[0], tainted, flow); ok {
					if flow.addReturn(u.obj, src) {
						changed = true
					}
				}
			}
			return true
		})
	}
	walk(u.decl.Body, false)
	return changed
}

func isLocalNonAdapterFunc(fn *types.Func, module string) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	p := fn.Pkg().Path()
	if !strings.HasPrefix(p, module+"/") && p != module {
		return false
	}
	rel := strings.TrimPrefix(p, module+"/")
	return rel != adapterPkgPrefix && !strings.HasPrefix(rel, adapterPkgPrefix+"/")
}

func collectFuncState(pkg *invariants.TypedPackage, fn *ast.FuncDecl, fnObj *types.Func, flow *identityFlow) (map[types.Object]string, map[types.Object]*ast.CompositeLit) {
	info := pkg.Info
	tainted := map[types.Object]string{}
	mapLits := map[types.Object]*ast.CompositeLit{}
	if fn.Type != nil && fn.Type.Params != nil {
		paramIdx := 0
		paramMap := flow.paramSources[fnObj]
		for _, field := range fn.Type.Params.List {
			if len(field.Names) == 0 {
				paramIdx++
				continue
			}
			for _, name := range field.Names {
				if obj := info.Defs[name]; obj != nil {
					if src := paramMap[paramIdx]; src != "" {
						tainted[obj] = src
					} else if label, ok := identityTypeLabel(obj.Type()); ok {
						tainted[obj] = label
					}
				}
				paramIdx++
			}
		}
	}
	for {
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
					if src, ok := identityExprLabel(pkg, stmt.Rhs[i], tainted, flow); ok {
						if markIdentTainted(info, lhs, src, tainted) {
							changed = true
						}
					}
				}
			case *ast.ValueSpec:
				for i, name := range stmt.Names {
					if obj := info.Defs[name]; obj != nil {
						if label, ok := identityTypeLabel(obj.Type()); ok && tainted[obj] == "" {
							tainted[obj] = label
							changed = true
						}
					}
					if i >= len(stmt.Values) {
						continue
					}
					if lit, ok := ast.Unparen(stmt.Values[i]).(*ast.CompositeLit); ok {
						if obj := info.Defs[name]; obj != nil {
							mapLits[obj] = lit
						}
					}
					if src, ok := identityExprLabel(pkg, stmt.Values[i], tainted, flow); ok {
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

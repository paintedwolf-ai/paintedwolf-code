package specsync

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func (a *sentinelAnalysis) resolveInterface(m *types.Func, tree handlerErrorTree) []*types.Func {
	if impls, ok := a.ifaces[m]; ok {
		return impls
	}
	recv := m.Type().(*types.Signature).Recv()
	if recv == nil {
		return nil
	}
	iface, ok := recv.Type().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var impls []*types.Func
	for _, named := range a.namedTypes {
		for _, cand := range []types.Type{named, types.NewPointer(named)} {
			if !types.Implements(cand, iface) {
				continue
			}
			sel, _, _ := types.LookupFieldOrMethod(cand, true, m.Pkg(), m.Name())
			if impl, ok := sel.(*types.Func); ok && impl.Pkg() != nil && tree.inScope(impl.Pkg().Path()) {
				impls = append(impls, impl)
				break
			}
		}
	}
	a.ifaces[m] = impls
	return impls
}

// computeSentinelProducers traces returned and wrapped error values across all
// in-scope packages to find functions whose returned error can carry each sentinel.
// Inspection sites such as errors.Is(err, sentinel) are excluded.
// polymorphicSentinelValidators names shared defense-in-depth validators on
// host/confined multiplexers (such as exec.LaunchPlan.validate) whose confined
// branches are reached only when a caller passes a confined LaunchPlan.
// Excluding the multiplexer from context-insensitive propagation prevents
// host-internal callers (e.g. gitexec HostLaunch) from being misclassified as
// confinement-refusal producers, while confinedLaunchConstructors below still
// attributes every confined exec call site (such as mcp/connector.go's
// PrepareCommand with AgentLaunch(LaunchLocalMCP, ...)).
var polymorphicSentinelValidators = map[string]bool{
	"(github.com/lycaon/lycaon/internal/exec.LaunchPlan).validate": true,
}

var confinedLaunchConstructors = map[string]bool{
	"github.com/lycaon/lycaon/internal/exec.AgentLaunch":          true,
	"github.com/lycaon/lycaon/internal/exec.BundledScannerLaunch": true,
	"github.com/lycaon/lycaon/internal/exec.DocumentCoreLaunch":   true,
	"github.com/lycaon/lycaon/internal/exec.OCREngineLaunch":      true,
}

func exprUsesConfinedLaunchConstructor(expr ast.Expr, info *types.Info) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn := calledFuncObj(call.Fun, info); fn != nil && confinedLaunchConstructors[fn.FullName()] {
			found = true
			return false
		}
		return true
	})
	return found
}

func (a *sentinelAnalysis) computeSentinelProducers(tree handlerErrorTree, typed *invariants.Program, sentinels map[*types.Var]bool) {
	// Collect concrete named types and function declarations in scope.
	var namedTypes []*types.Named
	funcDecls := map[*types.Func]funcDeclInfo{}
	for _, path := range typed.Order {
		if !tree.inScope(path) {
			continue
		}
		pkg := typed.Packages[path]
		if pkg == nil || pkg.Types == nil {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
				if named, ok := tn.Type().(*types.Named); ok {
					if _, isIface := named.Underlying().(*types.Interface); !isIface {
						namedTypes = append(namedTypes, named)
					}
				}
			}
		}
		if pkg.Info == nil {
			continue
		}
		for _, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fnDecl, ok := decl.(*ast.FuncDecl)
				if !ok || fnDecl.Body == nil {
					continue
				}
				if fnObj, ok := pkg.Info.Defs[fnDecl.Name].(*types.Func); ok {
					funcDecls[fnObj] = funcDeclInfo{decl: fnDecl, info: pkg.Info}
				}
			}
		}
	}

	a.namedTypes = namedTypes

	resolveIface := func(m *types.Func) []*types.Func {
		return a.resolveInterface(m, tree)
	}

	unwraps := newUnwrapResolver(funcDecls, sentinels, resolveIface)

	// Build returned-error flow summaries per function.
	summaries := map[*types.Func]*errorFlow{}
	for s := range sentinels {
		a.producers[s] = map[*types.Func]bool{}
	}

	var validatorFuncs []*types.Func
	validatorSet := map[*types.Func]bool{}
	for fnObj := range funcDecls {
		if polymorphicSentinelValidators[fnObj.FullName()] {
			validatorFuncs = append(validatorFuncs, fnObj)
			validatorSet[fnObj] = true
		}
	}
	for fnObj, di := range funcDecls {
		if validatorSet[fnObj] {
			continue
		}
		if !signatureReturnsError(fnObj.Type().(*types.Signature)) {
			continue
		}
		summaries[fnObj] = analyzeFunctionErrorReturns(di.decl, di.info, sentinels, resolveIface, unwraps, validatorFuncs, validatorSet)
	}
	// Analyze the validator functions themselves so confined exec call sites
	// referencing them still propagate their sentinels (without polluting
	// context-insensitive callers like HostLaunch).
	for _, fnObj := range validatorFuncs {
		di := funcDecls[fnObj]
		summaries[fnObj] = analyzeFunctionErrorReturns(di.decl, di.info, sentinels, resolveIface, unwraps, nil, nil)
	}

	// Fixed-point 1: determine which error parameters each function wraps into
	// its returned error, and activate matching call-argument flows.
	paramWraps := map[*types.Func]map[int]bool{}
	for fn, sum := range summaries {
		if len(sum.params) == 0 {
			continue
		}
		paramWraps[fn] = map[int]bool{}
		for idx := range sum.params {
			paramWraps[fn][idx] = true
		}
	}
	calleeWrapsParam := func(callee *types.Func, argIdx int) bool {
		if callee == nil {
			return false
		}
		if isInterfaceMethod(callee) {
			for _, impl := range resolveIface(callee) {
				if paramWraps[impl][argIdx] {
					return true
				}
			}
			return false
		}
		return paramWraps[callee][argIdx]
	}

	var activateCallArgs func(fn *types.Func, sum *errorFlow, args map[callArgKey]*errorFlow) bool
	activateCallArgs = func(fn *types.Func, sum *errorFlow, args map[callArgKey]*errorFlow) bool {
		changed := false
		for key, flow := range args {
			if !calleeWrapsParam(key.callee, key.argIdx) {
				continue
			}
			for s := range flow.direct {
				if !sum.direct[s] {
					sum.direct[s] = true
					changed = true
				}
			}
			for c := range flow.callees {
				if !sum.callees[c] {
					sum.callees[c] = true
					changed = true
				}
			}
			for pIdx := range flow.params {
				if paramWraps[fn] == nil {
					paramWraps[fn] = map[int]bool{}
				}
				if !paramWraps[fn][pIdx] {
					paramWraps[fn][pIdx] = true
					changed = true
				}
			}
			if activateCallArgs(fn, sum, flow.callArgs) {
				changed = true
			}
		}
		return changed
	}

	for changed := true; changed; {
		changed = false
		for fn, sum := range summaries {
			if activateCallArgs(fn, sum, sum.callArgs) {
				changed = true
			}
		}
	}

	// Fixed-point 2: propagate sentinel producers along returned-error edges.
	for s := range sentinels {
		prod := a.producers[s]
		for fn, sum := range summaries {
			if sum.direct[s] {
				prod[fn] = true
			}
		}
		for changed := true; changed; {
			changed = false
			for fn, sum := range summaries {
				if prod[fn] {
					continue
				}
				for callee := range sum.callees {
					if prod[callee] {
						prod[fn] = true
						changed = true
						break
					}
				}
			}
		}
	}
}

func signatureReturnsError(sig *types.Signature) bool {
	results := sig.Results()
	for i := 0; i < results.Len(); i++ {
		if types.Implements(results.At(i).Type(), errorInterfaceType) {
			return true
		}
	}
	return false
}

type callArgKey struct {
	callee *types.Func
	argIdx int
}

type errorFlow struct {
	direct   map[*types.Var]bool
	callees  map[*types.Func]bool
	params   map[int]bool
	callArgs map[callArgKey]*errorFlow
}

func newErrorFlow() *errorFlow {
	return &errorFlow{
		direct:   map[*types.Var]bool{},
		callees:  map[*types.Func]bool{},
		params:   map[int]bool{},
		callArgs: map[callArgKey]*errorFlow{},
	}
}

func (f *errorFlow) empty() bool {
	return len(f.direct) == 0 && len(f.callees) == 0 && len(f.params) == 0 && len(f.callArgs) == 0
}

func (f *errorFlow) merge(other *errorFlow) bool {
	return f.mergeWithAncestors(other, map[callArgKey]bool{})
}

func (f *errorFlow) mergeWithAncestors(other *errorFlow, ancestors map[callArgKey]bool) bool {
	if other == nil {
		return false
	}
	changed := false
	for s := range other.direct {
		if !f.direct[s] {
			f.direct[s] = true
			changed = true
		}
	}
	for c := range other.callees {
		if !f.callees[c] {
			f.callees[c] = true
			changed = true
		}
	}
	for p := range other.params {
		if !f.params[p] {
			f.params[p] = true
			changed = true
		}
	}
	for key, sub := range other.callArgs {
		if ancestors[key] {
			continue
		}
		ancestors[key] = true
		dstSub := f.callArgs[key]
		if dstSub == nil {
			dstSub = newErrorFlow()
			f.callArgs[key] = dstSub
			dstSub.mergeWithAncestors(sub, ancestors)
			changed = true
		} else if dstSub.mergeWithAncestors(sub, ancestors) {
			changed = true
		}
		delete(ancestors, key)
	}
	return changed
}

func (f *errorFlow) addCallArg(key callArgKey, argFlow *errorFlow) {
	if argFlow == nil || argFlow.empty() {
		return
	}
	dstSub := f.callArgs[key]
	if dstSub == nil {
		dstSub = newErrorFlow()
		f.callArgs[key] = dstSub
	}
	ancestors := map[callArgKey]bool{key: true}
	dstSub.mergeWithAncestors(argFlow, ancestors)
}

// analyzeFunctionErrorReturns inspects a function's returned-error flow,
// distinguishing actual wrapping (%w, errors.Join, Unwrap-propagated fields,
// and parameter-wrapping helpers) from diagnostic formatting (%v) or non-wrapping
// calls that consume an error without propagating it through errors.Is.
func analyzeFunctionErrorReturns(
	fnDecl *ast.FuncDecl,
	info *types.Info,
	sentinels map[*types.Var]bool,
	resolveIface func(*types.Func) []*types.Func,
	unwraps *unwrapResolver,
	confinedValidators []*types.Func,
	skipCallees map[*types.Func]bool,
) *errorFlow {
	out := newErrorFlow()

	// Map error-typed parameters to their 0-based argument positions.
	errorParams := map[*types.Var]int{}
	if fnDecl.Type.Params != nil {
		paramIdx := 0
		for _, field := range fnDecl.Type.Params.List {
			if len(field.Names) == 0 {
				paramIdx++
				continue
			}
			for _, name := range field.Names {
				if v, ok := info.Defs[name].(*types.Var); ok && types.Implements(v.Type(), errorInterfaceType) {
					errorParams[v] = paramIdx
				}
				paramIdx++
			}
		}
	}
	var namedErrorReturns []*types.Var
	if fnDecl.Type.Results != nil {
		for _, field := range fnDecl.Type.Results.List {
			for _, name := range field.Names {
				if v, ok := info.Defs[name].(*types.Var); ok && types.Implements(v.Type(), errorInterfaceType) {
					namedErrorReturns = append(namedErrorReturns, v)
				}
			}
		}
	}

	varFlows := map[*types.Var]*errorFlow{}

	var collectExpr func(expr ast.Expr, dst *errorFlow)
	collectExpr = func(expr ast.Expr, dst *errorFlow) {
		if expr == nil {
			return
		}
		switch node := expr.(type) {
		case *ast.ParenExpr:
			collectExpr(node.X, dst)
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				if lit, ok := node.X.(*ast.CompositeLit); ok {
					collectCompositeLit(lit, info.TypeOf(node), info, unwraps, collectExpr, dst)
					return
				}
			}
		case *ast.CompositeLit:
			collectCompositeLit(node, info.TypeOf(node), info, unwraps, collectExpr, dst)
		case *ast.CallExpr:
			if isErrorInspectorCall(node, info) {
				return
			}
			fn := calledFuncObj(node.Fun, info)
			if fn == nil {
				return
			}
			switch fn.FullName() {
			case "fmt.Errorf":
				for _, arg := range fmtErrorfWrapArgs(node, info) {
					collectExpr(arg, dst)
				}
				return
			case "errors.Join":
				for _, arg := range node.Args {
					collectExpr(arg, dst)
				}
				return
			}
			sig, ok := fn.Type().(*types.Signature)
			if !ok || !signatureReturnsError(sig) {
				return
			}
			if isInterfaceMethod(fn) {
				for _, impl := range resolveIface(fn) {
					if !skipCallees[impl] {
						dst.callees[impl] = true
					}
				}
			} else if !skipCallees[fn] {
				dst.callees[fn] = true
			}
			for i, arg := range node.Args {
				if len(confinedValidators) > 0 && exprUsesConfinedLaunchConstructor(arg, info) {
					for _, vf := range confinedValidators {
						dst.callees[vf] = true
					}
				}
				paramPos := callParamIndex(sig, i)
				if paramPos < 0 || !paramCanCarryError(sig, paramPos) {
					continue
				}
				argFlow := newErrorFlow()
				collectExpr(arg, argFlow)
				dst.addCallArg(callArgKey{callee: fn, argIdx: paramPos}, argFlow)
			}
		case *ast.Ident:
			if v, ok := info.Uses[node].(*types.Var); ok {
				if sentinels[v] {
					dst.direct[v] = true
				}
				if pIdx, ok := errorParams[v]; ok {
					dst.params[pIdx] = true
				}
				if vf := varFlows[v]; vf != nil {
					dst.merge(vf)
				}
			}
		case *ast.SelectorExpr:
			if v, ok := info.Uses[node.Sel].(*types.Var); ok && sentinels[v] {
				dst.direct[v] = true
			}
		case *ast.TypeAssertExpr:
			collectExpr(node.X, dst)
		case *ast.IndexExpr:
			collectExpr(node.X, dst)
		}
	}

	// Pass 1: collect assignments to local error-typed variables until fixed point.
	type varAssign struct {
		v   *types.Var
		rhs ast.Expr
	}
	var assigns []varAssign
	ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				ident, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				v := resolvedVar(ident, info)
				if v == nil || !types.Implements(v.Type(), errorInterfaceType) {
					continue
				}
				rhs := stmt.Rhs[0]
				if len(stmt.Rhs) == len(stmt.Lhs) {
					rhs = stmt.Rhs[i]
				}
				assigns = append(assigns, varAssign{v: v, rhs: rhs})
			}
		case *ast.ValueSpec:
			for i, name := range stmt.Names {
				if i >= len(stmt.Values) {
					break
				}
				v, ok := info.Defs[name].(*types.Var)
				if !ok || !types.Implements(v.Type(), errorInterfaceType) {
					continue
				}
				assigns = append(assigns, varAssign{v: v, rhs: stmt.Values[i]})
			}
		}
		return true
	})

	for changed := true; changed; {
		changed = false
		for _, a := range assigns {
			if varFlows[a.v] == nil {
				varFlows[a.v] = newErrorFlow()
			}
			tmp := newErrorFlow()
			collectExpr(a.rhs, tmp)
			if varFlows[a.v].merge(tmp) {
				changed = true
			}
		}
	}

	// Pass 2: inspect return statements of this function.
	ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		if len(ret.Results) == 0 {
			for _, nr := range namedErrorReturns {
				if vf := varFlows[nr]; vf != nil {
					out.merge(vf)
				}
			}
			return true
		}
		for _, res := range ret.Results {
			collectExpr(res, out)
		}
		return true
	})

	return out
}

func collectCompositeLit(
	lit *ast.CompositeLit,
	litType types.Type,
	info *types.Info,
	unwraps *unwrapResolver,
	collectExpr func(ast.Expr, *errorFlow),
	dst *errorFlow,
) {
	baseType := info.TypeOf(lit)
	if baseType != nil {
		if st, isStruct := baseType.Underlying().(*types.Struct); isStruct {
			if !implementsUnwrap(litType) && !implementsUnwrap(baseType) {
				return
			}
			behavior := unwraps.resolve(litType, baseType, st)
			for s := range behavior.direct {
				dst.direct[s] = true
			}
			for c := range behavior.callees {
				dst.callees[c] = true
			}
			if !behavior.all {
				for i, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if ident, ok := kv.Key.(*ast.Ident); ok {
							if fieldVar, ok := info.Uses[ident].(*types.Var); ok && behavior.fields[fieldVar] {
								collectExpr(kv.Value, dst)
							}
						}
					} else if i < st.NumFields() && behavior.fields[st.Field(i)] {
						collectExpr(elt, dst)
					}
				}
				return
			}
		}
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			collectExpr(kv.Value, dst)
		} else {
			collectExpr(elt, dst)
		}
	}
}

func resolvedVar(ident *ast.Ident, info *types.Info) *types.Var {
	if obj, ok := info.Defs[ident].(*types.Var); ok {
		return obj
	}
	if obj, ok := info.Uses[ident].(*types.Var); ok {
		return obj
	}
	return nil
}

func callParamIndex(sig *types.Signature, argIdx int) int {
	n := sig.Params().Len()
	if n == 0 {
		return -1
	}
	if argIdx < n {
		return argIdx
	}
	if sig.Variadic() {
		return n - 1
	}
	return -1
}

func paramCanCarryError(sig *types.Signature, paramIdx int) bool {
	t := sig.Params().At(paramIdx).Type()
	if sig.Variadic() && paramIdx == sig.Params().Len()-1 {
		if sl, ok := t.(*types.Slice); ok {
			t = sl.Elem()
		}
	}
	if types.Implements(t, errorInterfaceType) {
		return true
	}
	if iface, ok := t.Underlying().(*types.Interface); ok && iface.Empty() {
		return true
	}
	return false
}

func isErrorInspectorCall(call *ast.CallExpr, info *types.Info) bool {
	fn := calledFuncObj(call.Fun, info)
	if fn == nil {
		return false
	}
	name := fn.FullName()
	return name == "errors.Is" || name == "errors.As"
}

func calledFuncObj(fun ast.Expr, info *types.Info) *types.Func {
	switch e := fun.(type) {
	case *ast.Ident:
		if fn, ok := info.Uses[e].(*types.Func); ok {
			return fn
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[e]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn
			}
		}
		if fn, ok := info.Uses[e.Sel].(*types.Func); ok {
			return fn
		}
	}
	return nil
}

func isInterfaceMethod(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	_, isIface := sig.Recv().Type().Underlying().(*types.Interface)
	return isIface
}

package specsync

import (
	"go/ast"
	"go/token"
	"go/types"
	"net/http"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/ssa"
)

// guardedEmitter is an HTTP-layer error emitter whose entry guard requires
// errors.Is(errParam, sentinel) before any error response is written.
type guardedEmitter struct {
	fn       *ssa.Function
	errParam int
	sentinel *types.Var
}

// guardedFallbackEdge links a 500-only fallback (such as Responder.InternalError)
// to a guardedEmitter it delegates its error parameter to.
type guardedFallbackEdge struct {
	caller         *ssa.Function
	callerErrParam int
	emitter        guardedEmitter
}

// sentinelAnalysis holds the sentinel-guarded emitters, 500 fallback edges, and
// per-sentinel producer sets derived from the typed module without hardcoded names.
type sentinelAnalysis struct {
	emitters     map[*ssa.Function]guardedEmitter
	fallbacks    map[*ssa.Function][]guardedFallbackEdge
	guardedCodes map[string]bool
	producers    map[*types.Var]map[*types.Func]bool
	ifaces       map[*types.Func][]*types.Func
}

var errorInterfaceType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

func buildSentinelAnalysis(p *handlerErrorProgram, typed *invariants.Program, status func(string) int) *sentinelAnalysis {
	a := &sentinelAnalysis{
		emitters:     map[*ssa.Function]guardedEmitter{},
		fallbacks:    map[*ssa.Function][]guardedFallbackEdge{},
		guardedCodes: map[string]bool{},
		producers:    map[*types.Var]map[*types.Func]bool{},
		ifaces:       map[*types.Func][]*types.Func{},
	}
	for fn := range p.funcs {
		if !p.inLayer(fnPackage(fn)) {
			continue
		}
		if ge, ok := detectGuardedEmitter(fn); ok {
			a.emitters[fn] = ge
			for code := range p.emittedIn(fn).codes {
				a.guardedCodes[code] = true
			}
		}
	}
	if len(a.emitters) == 0 {
		return a
	}

	sentinels := map[*types.Var]bool{}
	for fn := range p.funcs {
		if !p.inLayer(fnPackage(fn)) {
			continue
		}
		if !emitsOnlyInternalStatus(p.emittedIn(fn).codes, status) {
			continue
		}
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				call, ok := instr.(ssa.CallInstruction)
				if !ok {
					continue
				}
				common := call.Common()
				callee := common.StaticCallee()
				ge, ok := a.emitters[callee]
				if !ok {
					continue
				}
				arg := callArg(common, ge.errParam)
				paramIdx, ok := errorParamIndex(arg, fn)
				if !ok {
					continue
				}
				a.fallbacks[fn] = append(a.fallbacks[fn], guardedFallbackEdge{
					caller:         fn,
					callerErrParam: paramIdx,
					emitter:        ge,
				})
				sentinels[ge.sentinel] = true
			}
		}
	}
	if len(sentinels) == 0 {
		return a
	}

	a.computeSentinelProducers(p.tree, typed, sentinels)
	return a
}

func emitsOnlyInternalStatus(codes map[string]bool, status func(string) int) bool {
	if len(codes) == 0 || status == nil {
		return false
	}
	for code := range codes {
		if status(code) != http.StatusInternalServerError {
			return false
		}
	}
	return true
}

// detectGuardedEmitter recognizes a function whose entry block immediately
// returns when errors.Is(errParam, sentinel) is false.
func detectGuardedEmitter(fn *ssa.Function) (guardedEmitter, bool) {
	if len(fn.Blocks) == 0 {
		return guardedEmitter{}, false
	}
	entry := fn.Blocks[0]
	ifInstr, ok := entry.Instrs[len(entry.Instrs)-1].(*ssa.If)
	if !ok {
		return guardedEmitter{}, false
	}
	cond := ifInstr.Cond
	negated := false
	if unop, ok := cond.(*ssa.UnOp); ok && unop.Op == token.NOT {
		cond = unop.X
		negated = true
	}
	call, ok := cond.(*ssa.Call)
	if !ok {
		return guardedEmitter{}, false
	}
	callee := call.Call.StaticCallee()
	if callee == nil || callee.Object() == nil || callee.Object().(*types.Func).FullName() != "errors.Is" {
		return guardedEmitter{}, false
	}
	if len(call.Call.Args) != 2 {
		return guardedEmitter{}, false
	}
	// The non-matching successor must immediately return without emitting.
	exitBlock := entry.Succs[1]
	if negated {
		exitBlock = entry.Succs[0]
	}
	if !isEarlyReturnBlock(exitBlock) {
		return guardedEmitter{}, false
	}
	errIdx, ok := errorParamIndex(call.Call.Args[0], fn)
	if !ok {
		return guardedEmitter{}, false
	}
	sentinel, ok := sentinelGlobalVar(call.Call.Args[1])
	if !ok {
		return guardedEmitter{}, false
	}
	return guardedEmitter{fn: fn, errParam: errIdx, sentinel: sentinel}, true
}

func isEarlyReturnBlock(b *ssa.BasicBlock) bool {
	if b == nil || len(b.Instrs) == 0 {
		return false
	}
	if _, ok := b.Instrs[len(b.Instrs)-1].(*ssa.Return); !ok {
		return false
	}
	for _, instr := range b.Instrs {
		if _, isCall := instr.(ssa.CallInstruction); isCall {
			return false
		}
	}
	return true
}

func errorParamIndex(v ssa.Value, fn *ssa.Function) (int, bool) {
	for {
		switch x := v.(type) {
		case *ssa.Parameter:
			for i, p := range fn.Params {
				if p == x && types.Implements(p.Type(), errorInterfaceType) {
					return i, true
				}
			}
			return -1, false
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		default:
			return -1, false
		}
	}
}

func sentinelGlobalVar(v ssa.Value) (*types.Var, bool) {
	for {
		switch x := v.(type) {
		case *ssa.UnOp:
			if x.Op == token.MUL {
				v = x.X
				continue
			}
			return nil, false
		case *ssa.Global:
			if obj, ok := x.Object().(*types.Var); ok {
				return obj, true
			}
			return nil, false
		case *ssa.ChangeInterface:
			v = x.X
		case *ssa.MakeInterface:
			v = x.X
		default:
			return nil, false
		}
	}
}

// computeSentinelProducers traces returned and wrapped error values across all
// in-scope packages to find functions whose returned error can carry each sentinel.
// Inspection sites such as errors.Is(err, sentinel) are excluded.
func (a *sentinelAnalysis) computeSentinelProducers(tree handlerErrorTree, typed *invariants.Program, sentinels map[*types.Var]bool) {
	// Collect concrete named types in scope for interface method resolution.
	var namedTypes []*types.Named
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
	}

	resolveIface := func(m *types.Func) []*types.Func {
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
		for _, named := range namedTypes {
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

	// Build returned-error edges and direct sentinel returns per function.
	callEdges := map[*types.Func][]*types.Func{}
	for s := range sentinels {
		a.producers[s] = map[*types.Func]bool{}
	}

	for _, path := range typed.Order {
		if !tree.inScope(path) {
			continue
		}
		pkg := typed.Packages[path]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		for _, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fnDecl, ok := decl.(*ast.FuncDecl)
				if !ok || fnDecl.Body == nil {
					continue
				}
				fnObj, ok := pkg.Info.Defs[fnDecl.Name].(*types.Func)
				if !ok || !signatureReturnsError(fnObj.Type().(*types.Signature)) {
					continue
				}
				direct, callees := analyzeFunctionErrorReturns(fnDecl.Body, pkg.Info, sentinels, resolveIface)
				for s := range direct {
					a.producers[s][fnObj] = true
				}
				if len(callees) > 0 {
					callEdges[fnObj] = callees
				}
			}
		}
	}

	// Fixed-point propagation: if fn returns/wraps an error from callee and
	// callee produces sentinel, then fn produces sentinel.
	for s := range sentinels {
		prod := a.producers[s]
		changed := true
		for changed {
			changed = false
			for fn, callees := range callEdges {
				if prod[fn] {
					continue
				}
				for _, callee := range callees {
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

// analyzeFunctionErrorReturns inspects a function body to find:
//   - direct: sentinels directly returned or wrapped into a returned error
//   - callees: error-returning functions whose result flows into a return
//
// References inside errors.Is/errors.As calls are excluded because they inspect
// errors rather than producing or wrapping them.
func analyzeFunctionErrorReturns(
	body *ast.BlockStmt,
	info *types.Info,
	sentinels map[*types.Var]bool,
	resolveIface func(*types.Func) []*types.Func,
) (map[*types.Var]bool, []*types.Func) {
	direct := map[*types.Var]bool{}
	calleeSet := map[*types.Func]bool{}

	// Track which local error variables receive sentinels or error-returning calls.
	varDirect := map[*types.Var]map[*types.Var]bool{}
	varCallees := map[*types.Var]map[*types.Func]bool{}

	var collectExpr func(expr ast.Expr, outDirect map[*types.Var]bool, outCallees map[*types.Func]bool)
	collectExpr = func(expr ast.Expr, outDirect map[*types.Var]bool, outCallees map[*types.Func]bool) {
		if expr == nil {
			return
		}
		ast.Inspect(expr, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				if isErrorInspectorCall(node, info) {
					return false
				}
				if fn := calledFuncObj(node.Fun, info); fn != nil {
					if sig, ok := fn.Type().(*types.Signature); ok && signatureReturnsError(sig) {
						if isInterfaceMethod(fn) {
							for _, impl := range resolveIface(fn) {
								outCallees[impl] = true
							}
						} else {
							outCallees[fn] = true
						}
					}
				}
				// Descend into arguments so wrapping calls like fmt.Errorf("%w", err)
				// or RejectCause(..., err) propagate inner sentinels and error calls.
				for _, arg := range node.Args {
					collectExpr(arg, outDirect, outCallees)
				}
				return false
			case *ast.Ident:
				if v, ok := info.Uses[node].(*types.Var); ok {
					if sentinels[v] {
						outDirect[v] = true
					}
					for s := range varDirect[v] {
						outDirect[s] = true
					}
					for c := range varCallees[v] {
						outCallees[c] = true
					}
				}
			}
			return true
		})
	}

	// Pass 1: collect assignments to local error-typed variables.
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range assign.Lhs {
			ident, ok := lhs.(*ast.Ident)
			if !ok {
				continue
			}
			var v *types.Var
			if obj, ok := info.Defs[ident].(*types.Var); ok {
				v = obj
			} else if obj, ok := info.Uses[ident].(*types.Var); ok {
				v = obj
			}
			if v == nil || !types.Implements(v.Type(), errorInterfaceType) {
				continue
			}
			rhs := assign.Rhs[0]
			if len(assign.Rhs) == len(assign.Lhs) {
				rhs = assign.Rhs[i]
			}
			if varDirect[v] == nil {
				varDirect[v] = map[*types.Var]bool{}
			}
			if varCallees[v] == nil {
				varCallees[v] = map[*types.Func]bool{}
			}
			collectExpr(rhs, varDirect[v], varCallees[v])
		}
		return true
	})

	// Pass 2: inspect return statements (and function literals that return errors).
	ast.Inspect(body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		for _, res := range ret.Results {
			collectExpr(res, direct, calleeSet)
		}
		return true
	})

	out := make([]*types.Func, 0, len(calleeSet))
	for fn := range calleeSet {
		out = append(out, fn)
	}
	return direct, out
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

// fallbackEdgeAttainable checks whether any call site of edge.caller reachable
// from roots can pass an error flowing from a producer of edge.emitter.sentinel.
// Unresolved error sources are returned explicitly rather than silently pruned.
func (p *handlerErrorProgram) fallbackEdgeAttainable(
	edge guardedFallbackEdge,
	reached map[*ssa.Function]bool,
) (attainable bool, unresolved []string) {
	prod := p.sentinels.producers[edge.emitter.sentinel]
	seen := map[ssa.Value]bool{}

	var checkValue func(v ssa.Value, fn *ssa.Function)
	checkValue = func(v ssa.Value, fn *ssa.Function) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		switch val := v.(type) {
		case *ssa.Const:
			// nil error cannot carry a sentinel.
		case *ssa.ChangeInterface:
			checkValue(val.X, fn)
		case *ssa.MakeInterface:
			checkValue(val.X, fn)
		case *ssa.Phi:
			for _, e := range val.Edges {
				checkValue(e, fn)
			}
		case *ssa.Extract:
			checkValue(val.Tuple, fn)
		case *ssa.Call:
			p.checkErrorCall(&val.Call, fn, prod, &attainable, &unresolved, checkValue)
		case *ssa.Parameter:
			paramIdx := -1
			for i, param := range fn.Params {
				if param == val {
					paramIdx = i
					break
				}
			}
			if paramIdx < 0 {
				unresolved = append(unresolved, p.site(v, fn))
				return
			}
			// Trace through every caller of fn within the handler's reached set.
			foundCaller := false
			for _, cs := range p.callSites[fn] {
				if !reached[cs.fn] {
					continue
				}
				foundCaller = true
				checkValue(callArg(cs.common, paramIdx), cs.fn)
			}
			if !foundCaller {
				// Parameter of a root handler itself has no internal caller.
				unresolved = append(unresolved, p.site(v, fn))
			}
		case *ssa.UnOp:
			if val.Op == token.MUL {
				if g, ok := val.X.(*ssa.Global); ok {
					if obj, ok := g.Object().(*types.Var); ok && obj == edge.emitter.sentinel {
						attainable = true
						return
					}
					return
				}
			}
			unresolved = append(unresolved, p.site(v, fn))
		case *ssa.FieldAddr, *ssa.Alloc, *ssa.TypeAssert:
			// Struct/concrete error values built locally in the HTTP layer.
			if ta, ok := val.(*ssa.TypeAssert); ok {
				checkValue(ta.X, fn)
				return
			}
		default:
			unresolved = append(unresolved, p.site(v, fn))
		}
	}

	for _, cs := range p.callSites[edge.caller] {
		if !reached[cs.fn] {
			continue
		}
		checkValue(callArg(cs.common, edge.callerErrParam), cs.fn)
	}
	return attainable, unresolved
}

func (p *handlerErrorProgram) checkErrorCall(
	common *ssa.CallCommon,
	fn *ssa.Function,
	prod map[*types.Func]bool,
	attainable *bool,
	unresolved *[]string,
	checkValue func(ssa.Value, *ssa.Function),
) {
	if common.IsInvoke() {
		method := common.Method
		if method == nil {
			*unresolved = append(*unresolved, p.site(common.Value, fn))
			return
		}
		if method.Pkg() == nil || !p.tree.inScope(method.Pkg().Path()) {
			return
		}
		impls := p.sentinels.ifaces[method]
		if len(impls) == 0 {
			// Check whether any concrete type implements this in-scope interface method.
			for _, named := range p.programTypes {
				if recv := method.Type().(*types.Signature).Recv(); recv != nil {
					if iface, ok := recv.Type().Underlying().(*types.Interface); ok {
						for _, cand := range []types.Type{named, types.NewPointer(named)} {
							if !types.Implements(cand, iface) {
								continue
							}
							sel, _, _ := types.LookupFieldOrMethod(cand, true, method.Pkg(), method.Name())
							if impl, ok := sel.(*types.Func); ok && impl.Pkg() != nil && p.tree.inScope(impl.Pkg().Path()) {
								impls = append(impls, impl)
								break
							}
						}
					}
				}
			}
			p.sentinels.ifaces[method] = impls
		}
		if len(impls) == 0 {
			*unresolved = append(*unresolved, p.site(common.Value, fn))
			return
		}
		for _, impl := range impls {
			if prod[impl] {
				*attainable = true
			}
		}
		return
	}

	callee := common.StaticCallee()
	if callee == nil {
		// Function-value call (closure, callback field, etc.).
		if fnVal := functionValue(common.Value); fnVal != nil {
			callee = fnVal
		} else {
			*unresolved = append(*unresolved, p.site(common.Value, fn))
			return
		}
	}
	if obj, ok := callee.Object().(*types.Func); ok {
		if prod[obj] {
			*attainable = true
		}
		if obj.FullName() == "fmt.Errorf" || obj.FullName() == "errors.Join" {
			for _, arg := range common.Args {
				traceErrorSliceOrValue(arg, fn, checkValue)
			}
			return
		}
		if obj.Pkg() == nil || !p.tree.inScope(obj.Pkg().Path()) {
			return
		}
	}
	// If the callee is an HTTP-layer helper in SSA, trace its returned error values.
	if p.inLayer(fnPackage(callee)) {
		for _, block := range callee.Blocks {
			if len(block.Instrs) == 0 {
				continue
			}
			ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return)
			if !ok {
				continue
			}
			for _, res := range ret.Results {
				if types.Implements(res.Type(), errorInterfaceType) {
					checkValue(res, callee)
				}
			}
		}
	}
}

func traceErrorSliceOrValue(v ssa.Value, fn *ssa.Function, checkValue func(ssa.Value, *ssa.Function)) {
	if sl, ok := v.(*ssa.Slice); ok {
		if alloc, ok := sl.X.(*ssa.Alloc); ok {
			for _, ref := range *alloc.Referrers() {
				if idx, ok := ref.(*ssa.IndexAddr); ok {
					for _, iref := range *idx.Referrers() {
						if st, ok := iref.(*ssa.Store); ok && st.Addr == idx {
							if types.Implements(st.Val.Type(), errorInterfaceType) {
								checkValue(st.Val, fn)
							} else if mi, ok := st.Val.(*ssa.MakeInterface); ok && types.Implements(mi.X.Type(), errorInterfaceType) {
								checkValue(mi.X, fn)
							}
						}
					}
				}
			}
			return
		}
	}
	if types.Implements(v.Type(), errorInterfaceType) {
		checkValue(v, fn)
	}
}

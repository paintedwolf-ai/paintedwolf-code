package specsync

import (
	"go/constant"
	"go/token"
	"go/types"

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
	namedTypes   []*types.Named
	ifaces       map[*types.Func][]*types.Func
}

func buildSentinelAnalysis(p *handlerErrorProgram, typed *invariants.Program, _ func(string) int) *sentinelAnalysis {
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
				for code := range p.emittedIn(ge.fn).codes {
					a.guardedCodes[code] = true
				}
			}
		}
	}
	if len(sentinels) == 0 {
		return a
	}

	a.computeSentinelProducers(p.tree, typed, sentinels)
	return a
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

// fallbackEdgeAttainable checks whether any call site of edge.caller reachable
// from roots can pass an error flowing from a producer of edge.emitter.sentinel.
// Unresolved error sources are returned explicitly rather than silently pruned.
func (p *handlerErrorProgram) fallbackEdgeAttainable(
	edge guardedFallbackEdge,
	reached map[*ssa.Function]bool,
) (attainable bool, unresolved []handlerIssue) {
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
			p.checkErrorCall(&val.Call, fn, reached, prod, &attainable, &unresolved, checkValue)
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
				switch target := val.X.(type) {
				case *ssa.Global:
					if obj, ok := target.Object().(*types.Var); ok && obj == edge.emitter.sentinel {
						attainable = true
					}
					return
				case *ssa.Alloc:
					if refs := target.Referrers(); refs != nil {
						for _, ref := range *refs {
							switch r := ref.(type) {
							case *ssa.Store:
								if r.Addr == target {
									checkValue(r.Val, fn)
								}
							case *ssa.FieldAddr:
								if !implementsUnwrap(target.Type()) && !implementsUnwrap(val.Type()) {
									continue
								}
								if frefs := r.Referrers(); frefs != nil {
									for _, fref := range *frefs {
										if st, ok := fref.(*ssa.Store); ok && st.Addr == r {
											checkValue(st.Val, fn)
										}
									}
								}
							}
						}
					}
					return
				case *ssa.FieldAddr:
					// Follow local stores into the struct field. A struct received
					// from elsewhere, such as over a channel, holds what any store
					// into that field writes; with none visible, report unresolved.
					stored := false
					if frefs := target.Referrers(); frefs != nil {
						for _, fref := range *frefs {
							if st, ok := fref.(*ssa.Store); ok && st.Addr == target {
								stored = true
								checkValue(st.Val, fn)
							}
						}
					}
					if stored {
						return
					}
					field, _ := errorFieldOf(target)
					stores := p.errorStores[field]
					for _, store := range stores {
						checkValue(store.value, store.fn)
					}
					if len(stores) == 0 {
						unresolved = append(unresolved, p.site(v, fn))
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
	reached map[*ssa.Function]bool,
	prod map[*types.Func]bool,
	attainable *bool,
	unresolved *[]handlerIssue,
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
		impls := p.sentinels.resolveInterface(method, p.tree)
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

	var callees []*ssa.Function
	if callee := common.StaticCallee(); callee != nil {
		callees = []*ssa.Function{callee}
	} else {
		callees = p.resolveFuncValues(common.Value, fn, reached)
		if len(callees) == 0 {
			*unresolved = append(*unresolved, p.site(common.Value, fn))
			return
		}
	}
	for _, callee := range callees {
		p.checkStaticErrorCallee(callee, common, fn, prod, attainable, checkValue)
	}
}

func (p *handlerErrorProgram) checkStaticErrorCallee(
	callee *ssa.Function,
	common *ssa.CallCommon,
	fn *ssa.Function,
	prod map[*types.Func]bool,
	attainable *bool,
	checkValue func(ssa.Value, *ssa.Function),
) {
	if obj, ok := callee.Object().(*types.Func); ok {
		if prod[obj] {
			*attainable = true
		}
		if obj.FullName() == "fmt.Errorf" {
			traceFmtErrorfCall(common, fn, checkValue)
			return
		}
		if obj.FullName() == "errors.Join" {
			for _, arg := range common.Args {
				traceErrorSliceOrValue(arg, nil, fn, checkValue)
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

func (p *handlerErrorProgram) resolveFuncValues(v ssa.Value, fn *ssa.Function, reached map[*ssa.Function]bool) []*ssa.Function {
	var out []*ssa.Function
	seen := map[ssa.Value]bool{}
	seenFn := map[*ssa.Function]bool{}
	var walk func(val ssa.Value, curFn *ssa.Function)
	walk = func(val ssa.Value, curFn *ssa.Function) {
		if val == nil || seen[val] {
			return
		}
		seen[val] = true
		if f := functionValue(val); f != nil {
			if !seenFn[f] {
				seenFn[f] = true
				out = append(out, f)
			}
			return
		}
		switch x := val.(type) {
		case *ssa.Phi:
			for _, e := range x.Edges {
				walk(e, curFn)
			}
		case *ssa.Parameter:
			paramIdx := -1
			for i, param := range curFn.Params {
				if param == x {
					paramIdx = i
					break
				}
			}
			if paramIdx < 0 {
				return
			}
			for _, cs := range p.callSites[curFn] {
				if !reached[cs.fn] {
					continue
				}
				walk(callArg(cs.common, paramIdx), cs.fn)
			}
		case *ssa.Extract:
			if call, ok := x.Tuple.(*ssa.Call); ok {
				if callee := call.Call.StaticCallee(); callee != nil {
					if p.inLayer(fnPackage(callee)) {
						for _, block := range callee.Blocks {
							if len(block.Instrs) == 0 {
								continue
							}
							if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok && x.Index < len(ret.Results) {
								walk(ret.Results[x.Index], callee)
							}
						}
					} else if !seenFn[callee] {
						// Returned callback from an outside-layer function (e.g.
						// projectcontrol.BeginMutation returning a wait func):
						// check the producing function itself.
						seenFn[callee] = true
						out = append(out, callee)
					}
				}
			}
		case *ssa.UnOp:
			if global, ok := x.X.(*ssa.Global); ok && x.Op == token.MUL {
				for _, stored := range p.globalStores[global] {
					walk(stored.value, stored.fn)
				}
			}
		case *ssa.Call:
			callee := x.Call.StaticCallee()
			if returnsItsArgument(callee) {
				walk(x.Call.Args[0], curFn)
				return
			}
			if callee != nil && p.inLayer(fnPackage(callee)) {
				for _, block := range callee.Blocks {
					if len(block.Instrs) == 0 {
						continue
					}
					if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok && len(ret.Results) > 0 {
						walk(ret.Results[0], callee)
					}
				}
			}
		}
	}
	walk(v, fn)
	return out
}

// returnsItsArgument reports a call whose result answers what its argument does.
func returnsItsArgument(callee *ssa.Function) bool {
	if callee == nil || callee.Object() == nil {
		return false
	}
	switch callee.Object().(*types.Func).FullName() {
	case "sync.OnceValue", "sync.OnceValues":
		return true
	}
	return false
}

func traceFmtErrorfCall(common *ssa.CallCommon, fn *ssa.Function, checkValue func(ssa.Value, *ssa.Function)) {
	if len(common.Args) < 2 {
		return
	}
	var allowed map[int]bool
	if c, ok := common.Args[0].(*ssa.Const); ok && c.Value != nil && c.Value.Kind() == constant.String {
		indices := fmtErrorfWrapArgIndices(constant.StringVal(c.Value))
		if len(indices) == 0 {
			return
		}
		allowed = make(map[int]bool, len(indices))
		for _, idx := range indices {
			allowed[idx] = true
		}
	}
	traceErrorSliceOrValue(common.Args[1], allowed, fn, checkValue)
}

func traceErrorSliceOrValue(v ssa.Value, allowedIndices map[int]bool, fn *ssa.Function, checkValue func(ssa.Value, *ssa.Function)) {
	if sl, ok := v.(*ssa.Slice); ok {
		if alloc, ok := sl.X.(*ssa.Alloc); ok {
			for _, ref := range *alloc.Referrers() {
				if idx, ok := ref.(*ssa.IndexAddr); ok {
					if allowedIndices != nil {
						if c, ok := idx.Index.(*ssa.Const); ok && c.Value != nil {
							if pos, ok := constant.Int64Val(c.Value); ok && !allowedIndices[int(pos)] {
								continue
							}
						}
					}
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

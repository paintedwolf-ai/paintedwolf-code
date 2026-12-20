package specsync

import (
	"go/ast"
	"go/constant"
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

var (
	errorNamedType        = types.Universe.Lookup("error").Type()
	errorInterfaceType    = errorNamedType.Underlying().(*types.Interface)
	unwrapSingleInterface = newUnwrapInterface(errorNamedType)
	unwrapMultiInterface  = newUnwrapInterface(types.NewSlice(errorNamedType))
)

func newUnwrapInterface(result types.Type) *types.Interface {
	sig := types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, nil, "", result)), false)
	iface := types.NewInterfaceType([]*types.Func{types.NewFunc(token.NoPos, nil, "Unwrap", sig)}, nil)
	iface.Complete()
	return iface
}

func implementsUnwrap(t types.Type) bool {
	if t == nil {
		return false
	}
	return types.Implements(t, unwrapSingleInterface) || types.Implements(t, unwrapMultiInterface)
}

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

	// Build returned-error flow summaries per function.
	summaries := map[*types.Func]*errorFlow{}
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
				summaries[fnObj] = analyzeFunctionErrorReturns(fnDecl, pkg.Info, sentinels, resolveIface)
			}
		}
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

	var activateCallArgs func(fn *types.Func, sum *errorFlow, args []callArgFlow) bool
	activateCallArgs = func(fn *types.Func, sum *errorFlow, args []callArgFlow) bool {
		changed := false
		for _, ca := range args {
			if !calleeWrapsParam(ca.callee, ca.argIdx) {
				continue
			}
			for s := range ca.flow.direct {
				if !sum.direct[s] {
					sum.direct[s] = true
					changed = true
				}
			}
			for c := range ca.flow.callees {
				if !sum.callees[c] {
					sum.callees[c] = true
					changed = true
				}
			}
			for pIdx := range ca.flow.params {
				if paramWraps[fn] == nil {
					paramWraps[fn] = map[int]bool{}
				}
				if !paramWraps[fn][pIdx] {
					paramWraps[fn][pIdx] = true
					changed = true
				}
			}
			if activateCallArgs(fn, sum, ca.flow.callArgs) {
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

type errorFlow struct {
	direct   map[*types.Var]bool
	callees  map[*types.Func]bool
	params   map[int]bool
	callArgs []callArgFlow
}

type callArgFlow struct {
	callee *types.Func
	argIdx int
	flow   *errorFlow
}

func newErrorFlow() *errorFlow {
	return &errorFlow{
		direct:  map[*types.Var]bool{},
		callees: map[*types.Func]bool{},
		params:  map[int]bool{},
	}
}

func (f *errorFlow) empty() bool {
	return len(f.direct) == 0 && len(f.callees) == 0 && len(f.params) == 0 && len(f.callArgs) == 0
}

func (f *errorFlow) merge(other *errorFlow) bool {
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
	if len(other.callArgs) > 0 {
		existing := len(f.callArgs)
		for _, ca := range other.callArgs {
			if !hasCallArgFlow(f.callArgs, ca) {
				f.callArgs = append(f.callArgs, ca)
			}
		}
		if len(f.callArgs) != existing {
			changed = true
		}
	}
	return changed
}

func hasCallArgFlow(list []callArgFlow, target callArgFlow) bool {
	for _, ca := range list {
		if ca.callee == target.callee && ca.argIdx == target.argIdx && ca.flow == target.flow {
			return true
		}
	}
	return false
}

// analyzeFunctionErrorReturns inspects a function's returned-error flow,
// distinguishing actual wrapping (%w, errors.Join, Unwrap-implementing structs,
// and parameter-wrapping helpers) from diagnostic formatting (%v) or non-wrapping
// calls that consume an error without propagating it through errors.Is.
func analyzeFunctionErrorReturns(
	fnDecl *ast.FuncDecl,
	info *types.Info,
	sentinels map[*types.Var]bool,
	resolveIface func(*types.Func) []*types.Func,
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
					collectCompositeLit(lit, info.TypeOf(node), info, collectExpr, dst)
					return
				}
			}
		case *ast.CompositeLit:
			collectCompositeLit(node, info.TypeOf(node), info, collectExpr, dst)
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
					dst.callees[impl] = true
				}
			} else {
				dst.callees[fn] = true
			}
			for i, arg := range node.Args {
				paramPos := callParamIndex(sig, i)
				if paramPos < 0 || !paramCanCarryError(sig, paramPos) {
					continue
				}
				argFlow := newErrorFlow()
				collectExpr(arg, argFlow)
				if !argFlow.empty() {
					dst.callArgs = append(dst.callArgs, callArgFlow{
						callee: fn,
						argIdx: paramPos,
						flow:   argFlow,
					})
				}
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
	collectExpr func(ast.Expr, *errorFlow),
	dst *errorFlow,
) {
	baseType := info.TypeOf(lit)
	if baseType != nil {
		if _, isStruct := baseType.Underlying().(*types.Struct); isStruct {
			if !implementsUnwrap(litType) && !implementsUnwrap(baseType) {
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

// fmtErrorfWrapArgs returns only the call arguments bound to %w verbs in a
// fmt.Errorf call. Diagnostic verbs like %v or %s do not wrap errors for
// errors.Is. If the format string is non-constant, all error-typed arguments
// are conservatively returned.
func fmtErrorfWrapArgs(call *ast.CallExpr, info *types.Info) []ast.Expr {
	if len(call.Args) < 2 {
		return nil
	}
	if tv, ok := info.Types[call.Args[0]]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		indices := fmtErrorfWrapArgIndices(constant.StringVal(tv.Value))
		var out []ast.Expr
		for _, idx := range indices {
			if 1+idx < len(call.Args) {
				out = append(out, call.Args[1+idx])
			}
		}
		return out
	}
	var out []ast.Expr
	for _, arg := range call.Args[1:] {
		if t := info.TypeOf(arg); t != nil && types.Implements(t, errorInterfaceType) {
			out = append(out, arg)
		}
	}
	return out
}

// fmtErrorfWrapArgIndices parses a Go fmt format string and returns the 0-based
// variadic argument indices corresponding to %w verbs.
func fmtErrorfWrapArgIndices(format string) []int {
	var indices []int
	argNum := 0
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		if i >= len(format) {
			break
		}
		if format[i] == '%' {
			continue
		}
		// Parse flags.
		for i < len(format) && (format[i] == '+' || format[i] == '-' || format[i] == '#' || format[i] == ' ' || format[i] == '0') {
			i++
		}
		explicitIdx := -1
		// Optional explicit index before width or verb.
		if idx, next, ok := parseFormatArgIndex(format, i); ok {
			explicitIdx = idx
			i = next
		}
		// Width: '*' or digits.
		if i < len(format) && format[i] == '*' {
			if explicitIdx >= 0 {
				argNum = explicitIdx + 1
				explicitIdx = -1
			} else {
				argNum++
			}
			i++
		} else {
			for i < len(format) && format[i] >= '0' && format[i] <= '9' {
				i++
			}
		}
		// Precision: '.' followed by optional [n], '*' or digits.
		if i < len(format) && format[i] == '.' {
			i++
			precIdx := -1
			if idx, next, ok := parseFormatArgIndex(format, i); ok {
				precIdx = idx
				i = next
			}
			if i < len(format) && format[i] == '*' {
				if precIdx >= 0 {
					argNum = precIdx + 1
				} else {
					argNum++
				}
				i++
			} else {
				for i < len(format) && format[i] >= '0' && format[i] <= '9' {
					i++
				}
			}
		}
		// Optional explicit index immediately before the verb.
		if idx, next, ok := parseFormatArgIndex(format, i); ok {
			explicitIdx = idx
			i = next
		}
		if i >= len(format) {
			break
		}
		verbArg := argNum
		if explicitIdx >= 0 {
			verbArg = explicitIdx
			argNum = explicitIdx + 1
		} else {
			argNum++
		}
		if format[i] == 'w' {
			indices = append(indices, verbArg)
		}
	}
	return indices
}

func parseFormatArgIndex(format string, i int) (int, int, bool) {
	if i >= len(format) || format[i] != '[' {
		return -1, i, false
	}
	j := i + 1
	val := 0
	digits := 0
	for j < len(format) && format[j] >= '0' && format[j] <= '9' {
		val = val*10 + int(format[j]-'0')
		digits++
		j++
	}
	if digits == 0 || j >= len(format) || format[j] != ']' || val <= 0 {
		return -1, i, false
	}
	return val - 1, j + 1, true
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

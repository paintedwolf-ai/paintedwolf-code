package specsync

import (
	"go/ast"
	"go/token"
	"go/types"
)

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

type funcDeclInfo struct {
	decl *ast.FuncDecl
	info *types.Info
}

// unwrapBehavior describes which struct fields and direct error sources an
// Unwrap() method actually exposes to errors.Is.
type unwrapBehavior struct {
	all     bool
	fields  map[*types.Var]bool
	direct  map[*types.Var]bool
	callees map[*types.Func]bool
}

func newUnwrapBehavior() *unwrapBehavior {
	return &unwrapBehavior{
		fields:  map[*types.Var]bool{},
		direct:  map[*types.Var]bool{},
		callees: map[*types.Func]bool{},
	}
}

func (u *unwrapBehavior) merge(other *unwrapBehavior) bool {
	if other == nil {
		return false
	}
	changed := false
	if other.all && !u.all {
		u.all = true
		changed = true
	}
	for f := range other.fields {
		if !u.fields[f] {
			u.fields[f] = true
			changed = true
		}
	}
	for s := range other.direct {
		if !u.direct[s] {
			u.direct[s] = true
			changed = true
		}
	}
	for c := range other.callees {
		if !u.callees[c] {
			u.callees[c] = true
			changed = true
		}
	}
	return changed
}

type unwrapResolver struct {
	funcDecls    map[*types.Func]funcDeclInfo
	sentinels    map[*types.Var]bool
	resolveIface func(*types.Func) []*types.Func
	cache        map[*types.Func]*unwrapBehavior
	inProgress   map[*types.Func]bool
}

func newUnwrapResolver(
	funcDecls map[*types.Func]funcDeclInfo,
	sentinels map[*types.Var]bool,
	resolveIface func(*types.Func) []*types.Func,
) *unwrapResolver {
	return &unwrapResolver{
		funcDecls:    funcDecls,
		sentinels:    sentinels,
		resolveIface: resolveIface,
		cache:        map[*types.Func]*unwrapBehavior{},
		inProgress:   map[*types.Func]bool{},
	}
}

func lookupUnwrapMethod(litType, baseType types.Type) (*types.Func, []int, bool) {
	for _, cand := range []types.Type{litType, baseType} {
		if !implementsUnwrap(cand) {
			continue
		}
		obj, index, _ := types.LookupFieldOrMethod(cand, true, nil, "Unwrap")
		if fn, ok := obj.(*types.Func); ok {
			return fn, index, true
		}
	}
	return nil, nil, false
}

// resolve returns the unwrapped fields and direct error sources for a struct
// composite literal of type (litType, baseType).
func (r *unwrapResolver) resolve(litType, baseType types.Type, st *types.Struct) *unwrapBehavior {
	fn, index, ok := lookupUnwrapMethod(litType, baseType)
	if !ok {
		return newUnwrapBehavior()
	}
	// Promoted Unwrap from an embedded struct field: only that embedded field
	// carries the outer struct's unwrapped state, plus any direct sentinels
	// returned by the promoted method itself.
	if len(index) > 1 {
		out := newUnwrapBehavior()
		if index[0] < st.NumFields() {
			out.fields[st.Field(index[0])] = true
		}
		inner := r.analyzeMethod(fn, nil)
		for s := range inner.direct {
			out.direct[s] = true
		}
		for c := range inner.callees {
			out.callees[c] = true
		}
		return out
	}
	return r.analyzeMethod(fn, st)
}

func (r *unwrapResolver) analyzeMethod(fn *types.Func, st *types.Struct) *unwrapBehavior {
	if cached, ok := r.cache[fn]; ok {
		return cached
	}
	if r.inProgress[fn] {
		return &unwrapBehavior{all: true}
	}
	di, ok := r.funcDecls[fn]
	if !ok || di.decl == nil || di.decl.Body == nil {
		// Unwrap method is outside in-scope AST (e.g. stdlib/third-party).
		res := &unwrapBehavior{all: true}
		r.cache[fn] = res
		return res
	}
	r.inProgress[fn] = true
	defer delete(r.inProgress, fn)

	if st == nil {
		if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
			rt := sig.Recv().Type()
			if ptr, ok := rt.(*types.Pointer); ok {
				rt = ptr.Elem()
			}
			st, _ = rt.Underlying().(*types.Struct)
		}
	}
	res := r.analyzeUnwrapBody(di.decl, di.info, st)
	r.cache[fn] = res
	return res
}

func (r *unwrapResolver) analyzeUnwrapBody(fnDecl *ast.FuncDecl, info *types.Info, st *types.Struct) *unwrapBehavior {
	out := newUnwrapBehavior()
	recvAliases := map[*types.Var]bool{}
	if fnDecl.Recv != nil && len(fnDecl.Recv.List) > 0 && len(fnDecl.Recv.List[0].Names) > 0 {
		if rv, ok := info.Defs[fnDecl.Recv.List[0].Names[0]].(*types.Var); ok {
			recvAliases[rv] = true
		}
	}
	var namedReturns []*types.Var
	if fnDecl.Type.Results != nil {
		for _, field := range fnDecl.Type.Results.List {
			for _, name := range field.Names {
				if v, ok := info.Defs[name].(*types.Var); ok {
					namedReturns = append(namedReturns, v)
				}
			}
		}
	}

	varStates := map[*types.Var]*unwrapBehavior{}

	var collect func(expr ast.Expr, dst *unwrapBehavior)
	collect = func(expr ast.Expr, dst *unwrapBehavior) {
		if expr == nil {
			return
		}
		switch node := expr.(type) {
		case *ast.ParenExpr:
			collect(node.X, dst)
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				if lit, ok := node.X.(*ast.CompositeLit); ok {
					r.collectUnwrapCompositeLit(lit, info.TypeOf(node), info, collect, dst)
					return
				}
			}
			collect(node.X, dst)
		case *ast.CompositeLit:
			r.collectUnwrapCompositeLit(node, info.TypeOf(node), info, collect, dst)
		case *ast.SelectorExpr:
			if field := receiverSelectedField(node, recvAliases, info, st); field != nil {
				dst.fields[field] = true
				return
			}
			if v, ok := info.Uses[node.Sel].(*types.Var); ok && r.sentinels[v] {
				dst.direct[v] = true
			}
		case *ast.Ident:
			if v, ok := info.Uses[node].(*types.Var); ok {
				if recvAliases[v] {
					dst.all = true
					return
				}
				if r.sentinels[v] {
					dst.direct[v] = true
				}
				if vs := varStates[v]; vs != nil {
					dst.merge(vs)
				}
			}
		case *ast.CallExpr:
			if isErrorInspectorCall(node, info) {
				return
			}
			if ident, ok := node.Fun.(*ast.Ident); ok {
				if b, ok := info.Uses[ident].(*types.Builtin); ok && b.Name() == "append" {
					for _, arg := range node.Args {
						collect(arg, dst)
					}
					return
				}
			}
			fn := calledFuncObj(node.Fun, info)
			if fn == nil {
				for _, arg := range node.Args {
					if exprUsesReceiver(arg, recvAliases, info) {
						dst.all = true
					}
				}
				return
			}
			switch fn.FullName() {
			case "fmt.Errorf":
				for _, arg := range fmtErrorfWrapArgs(node, info) {
					collect(arg, dst)
				}
				return
			case "errors.Join":
				for _, arg := range node.Args {
					collect(arg, dst)
				}
				return
			}
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				if fn.Name() == "Unwrap" {
					collect(sel.X, dst)
					return
				}
				if exprUsesReceiver(sel.X, recvAliases, info) {
					dst.all = true
					return
				}
			}
			for _, arg := range node.Args {
				if exprUsesReceiver(arg, recvAliases, info) {
					dst.all = true
				}
			}
			if sig, ok := fn.Type().(*types.Signature); ok && signatureReturnsError(sig) {
				if isInterfaceMethod(fn) {
					for _, impl := range r.resolveIface(fn) {
						dst.callees[impl] = true
					}
				} else {
					dst.callees[fn] = true
				}
			}
		case *ast.TypeAssertExpr:
			collect(node.X, dst)
		case *ast.IndexExpr:
			collect(node.X, dst)
		case *ast.SliceExpr:
			collect(node.X, dst)
		}
	}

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
				if v == nil {
					continue
				}
				rhs := stmt.Rhs[0]
				if len(stmt.Rhs) == len(stmt.Lhs) {
					rhs = stmt.Rhs[i]
				}
				if exprIsReceiver(rhs, recvAliases, info) {
					recvAliases[v] = true
				}
				assigns = append(assigns, varAssign{v: v, rhs: rhs})
			}
		case *ast.ValueSpec:
			for i, name := range stmt.Names {
				if i >= len(stmt.Values) {
					break
				}
				v, ok := info.Defs[name].(*types.Var)
				if !ok {
					continue
				}
				if exprIsReceiver(stmt.Values[i], recvAliases, info) {
					recvAliases[v] = true
				}
				assigns = append(assigns, varAssign{v: v, rhs: stmt.Values[i]})
			}
		}
		return true
	})

	for changed := true; changed; {
		changed = false
		for _, a := range assigns {
			if varStates[a.v] == nil {
				varStates[a.v] = newUnwrapBehavior()
			}
			tmp := newUnwrapBehavior()
			collect(a.rhs, tmp)
			if varStates[a.v].merge(tmp) {
				changed = true
			}
		}
	}

	ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		if len(ret.Results) == 0 {
			for _, nr := range namedReturns {
				if vs := varStates[nr]; vs != nil {
					out.merge(vs)
				}
			}
			return true
		}
		for _, res := range ret.Results {
			collect(res, out)
		}
		return true
	})
	return out
}

func (r *unwrapResolver) collectUnwrapCompositeLit(
	lit *ast.CompositeLit,
	litType types.Type,
	info *types.Info,
	collect func(ast.Expr, *unwrapBehavior),
	dst *unwrapBehavior,
) {
	baseType := info.TypeOf(lit)
	if baseType != nil {
		if st, isStruct := baseType.Underlying().(*types.Struct); isStruct {
			if !implementsUnwrap(litType) && !implementsUnwrap(baseType) {
				return
			}
			sub := r.resolve(litType, baseType, st)
			for s := range sub.direct {
				dst.direct[s] = true
			}
			for c := range sub.callees {
				dst.callees[c] = true
			}
			if !sub.all {
				for i, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if ident, ok := kv.Key.(*ast.Ident); ok {
							if fieldVar, ok := info.Uses[ident].(*types.Var); ok && sub.fields[fieldVar] {
								collect(kv.Value, dst)
							}
						}
					} else if i < st.NumFields() && sub.fields[st.Field(i)] {
						collect(elt, dst)
					}
				}
				return
			}
		}
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			collect(kv.Value, dst)
		} else {
			collect(elt, dst)
		}
	}
}

func receiverSelectedField(sel *ast.SelectorExpr, recvAliases map[*types.Var]bool, info *types.Info, st *types.Struct) *types.Var {
	if st == nil || len(recvAliases) == 0 {
		return nil
	}
	// Walk nested selector chains (e.g. e.inner.cause) to find the top-level
	// field selected directly off the receiver.
	cur := sel
	for {
		x := unparen(cur.X)
		if ident, ok := x.(*ast.Ident); ok {
			v, ok := info.Uses[ident].(*types.Var)
			if !ok || !recvAliases[v] {
				return nil
			}
			s, ok := info.Selections[cur]
			if !ok || s.Kind() != types.FieldVal || len(s.Index()) == 0 {
				return nil
			}
			idx := s.Index()[0]
			if idx < st.NumFields() {
				return st.Field(idx)
			}
			return nil
		}
		next, ok := x.(*ast.SelectorExpr)
		if !ok {
			return nil
		}
		cur = next
	}
}

func exprIsReceiver(expr ast.Expr, recvAliases map[*types.Var]bool, info *types.Info) bool {
	if ident, ok := unparen(expr).(*ast.Ident); ok {
		v, ok := info.Uses[ident].(*types.Var)
		return ok && recvAliases[v]
	}
	return false
}

func exprUsesReceiver(expr ast.Expr, recvAliases map[*types.Var]bool, info *types.Info) bool {
	if len(recvAliases) == 0 || expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		if ident, ok := n.(*ast.Ident); ok {
			if v, ok := info.Uses[ident].(*types.Var); ok && recvAliases[v] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func unparen(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

package failclosed

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ssa"
)

// errorFate is what a function does with one error.
type errorFate struct {
	// returned: the error, or an error made from it, is a result.
	returned bool
	// carried: it is kept, sent, or handed to code that is not a log.
	carried bool
	// compared are its comparisons with nil, matched the answers to whether
	// it is one particular error.
	compared []*ssa.BinOp
	matched  []ssa.Value
}

func (f *errorFate) passedOn() bool { return f.returned || f.carried }

// fateOf follows the error of a call through the function that made it.
func (p *storeProgram) fateOf(site *errorSite) *errorFate {
	if site.fate == nil {
		site.fate = &errorFate{}
		if value := errorValue(site.instr); value != nil {
			p.follow(value, site.fate)
		}
	}
	return site.fate
}

// errorValue is the error result of a call, or nil when nothing takes it.
func errorValue(instr ssa.CallInstruction) ssa.Value {
	call, ok := instr.(*ssa.Call)
	if !ok {
		return nil
	}
	return resultOf(call, errorResult(call.Common().Signature()))
}

func resultOf(call *ssa.Call, index int) ssa.Value {
	if call.Common().Signature().Results().Len() == 1 {
		return call
	}
	for _, ref := range *call.Referrers() {
		if extract, ok := ref.(*ssa.Extract); ok && extract.Index == index {
			return extract
		}
	}
	return nil
}

func (p *storeProgram) follow(start ssa.Value, fate *errorFate) {
	seen := map[ssa.Value]bool{}
	queue := []ssa.Value{start}
	push := func(v ssa.Value) {
		if v != nil && !seen[v] {
			seen[v] = true
			queue = append(queue, v)
		}
	}
	seen[start] = true
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		if v.Referrers() == nil {
			continue
		}
		for _, ref := range *v.Referrers() {
			switch ref := ref.(type) {
			case *ssa.Phi, *ssa.MakeInterface, *ssa.ChangeInterface, *ssa.ChangeType, *ssa.Convert, *ssa.Slice, *ssa.Extract, *ssa.TypeAssert:
				push(ref.(ssa.Value))
			case *ssa.UnOp:
				if ref.Op == token.MUL {
					push(ref)
				}
			case *ssa.BinOp:
				switch {
				case ref.Op != token.EQL && ref.Op != token.NEQ:
					push(ref)
				case isNil(ref.X) || isNil(ref.Y):
					fate.compared = append(fate.compared, ref)
				default:
					fate.matched = append(fate.matched, ref)
				}
			case *ssa.Return:
				if returnsAsError(ref, v) {
					fate.returned = true
				} else {
					fate.carried = true
				}
			case *ssa.Store:
				if ref.Val != v {
					continue
				}
				switch root := addressRoot(ref.Addr).(type) {
				case *ssa.Alloc:
					push(root)
				case *ssa.FreeVar:
					// The variable belongs to the enclosing function.
					bound := false
					for _, cell := range p.freeValues[root] {
						if cell, ok := cell.(*ssa.Alloc); ok {
							bound = true
							push(cell)
						}
					}
					if !bound {
						fate.carried = true
					}
				default:
					fate.carried = true
				}
			case *ssa.MakeClosure:
				for i, binding := range ref.Bindings {
					if binding == v {
						push(ref.Fn.(*ssa.Function).FreeVars[i])
					}
				}
			case ssa.CallInstruction:
				p.followCall(ref, v, fate, push)
			case *ssa.Send, *ssa.MapUpdate, *ssa.Panic:
				fate.carried = true
			}
		}
	}
}

// followCall follows an error into a call that takes it.
func (p *storeProgram) followCall(instr ssa.CallInstruction, v ssa.Value, fate *errorFate, push func(ssa.Value)) {
	common := instr.Common()
	call, _ := instr.(*ssa.Call)
	pushResults := func() {
		if call == nil {
			return
		}
		if common.Signature().Results().Len() == 1 {
			push(call)
		} else if value := resultOf(call, errorResult(common.Signature())); value != nil {
			push(value)
		}
	}
	if common.IsInvoke() {
		if common.Value == v {
			pushResults()
			return
		}
		if common.Method.Pkg() == nil || !isLog(common.Method.Pkg()) {
			fate.carried = true
		}
		return
	}
	callee := common.StaticCallee()
	if callee == nil {
		fate.carried = true
		return
	}
	if callee.Blocks == nil {
		obj, _ := callee.Object().(*types.Func)
		switch {
		case obj == nil || obj.Pkg() == nil:
			fate.carried = true
		case isLog(obj.Pkg()):
		case call != nil && isBool(call.Type()):
			fate.matched = append(fate.matched, call)
		case common.Signature().Results().Len() == 1 && (obj.Pkg().Path() == "fmt" || obj.Pkg().Path() == "errors" || obj.Pkg().Path() == "strings"):
			pushResults()
		default:
			fate.carried = true
		}
		return
	}
	for i, arg := range common.Args {
		if arg != v || i >= len(callee.Params) {
			continue
		}
		inner := p.paramFate(callee.Params[i])
		if inner.returned {
			pushResults()
		}
		if inner.carried {
			fate.carried = true
		}
		if inner.passedOn() || call == nil || common.Signature().Results().Len() == 0 {
			continue
		}
		if isBool(call.Type()) {
			fate.matched = append(fate.matched, call)
		} else {
			// The function answers with something it chose for this error.
			fate.carried = true
		}
	}
}

func (p *storeProgram) paramFate(param *ssa.Parameter) *errorFate {
	if fate, ok := p.params[param]; ok {
		return fate
	}
	fate := &errorFate{}
	p.params[param] = fate
	p.follow(param, fate)
	return fate
}

func isLog(pkg *types.Package) bool {
	return pkg.Path() == "log" || pkg.Path() == "log/slog"
}

func isBool(t types.Type) bool {
	basic, ok := t.Underlying().(*types.Basic)
	return ok && basic.Info()&types.IsBoolean != 0
}

func isNil(v ssa.Value) bool {
	constant, ok := v.(*ssa.Const)
	return ok && constant.IsNil()
}

func returnsAsError(ret *ssa.Return, v ssa.Value) bool {
	index := errorResult(ret.Parent().Signature)
	return index >= 0 && ret.Results[index] == v
}

// addressRoot is the variable an address lies in.
func addressRoot(addr ssa.Value) ssa.Value {
	for {
		switch at := addr.(type) {
		case *ssa.FieldAddr:
			addr = at.X
		case *ssa.IndexAddr:
			addr = at.X
		default:
			return addr
		}
	}
}

package reach

import (
	"go/types"

	"golang.org/x/tools/go/callgraph/rta"
	"golang.org/x/tools/go/ssa"
)

// reachedFrom analyzes the roots and keeps only the functions a call or a
// function value leads to. RTA also counts every exported method of a type held
// in an interface, because reflection could call it; no caller then shows in
// the source.
func reachedFrom(prog *ssa.Program, roots []*ssa.Function) *rta.Result {
	res := rta.Analyze(roots, false)
	w := callWalk{
		prog: prog, result: res,
		reached:      map[*ssa.Function]struct{ AddrTaken bool }{},
		implementers: implementersByMethod(prog, res),
		invoked:      map[*types.Func]bool{},
	}
	for _, root := range roots {
		w.reach(root)
	}
	for len(w.pending) > 0 {
		fn := w.pending[len(w.pending)-1]
		w.pending = w.pending[:len(w.pending)-1]
		w.visit(fn)
	}
	res.Reachable = w.reached
	return res
}

type callWalk struct {
	prog         *ssa.Program
	result       *rta.Result
	reached      map[*ssa.Function]struct{ AddrTaken bool }
	pending      []*ssa.Function
	implementers map[string][]types.Type
	invoked      map[*types.Func]bool
}

func (w *callWalk) reach(fn *ssa.Function) {
	if fn == nil {
		return
	}
	if _, seen := w.reached[fn]; seen {
		return
	}
	w.reached[fn] = w.result.Reachable[fn]
	w.pending = append(w.pending, fn)
}

func (w *callWalk) visit(fn *ssa.Function) {
	for _, b := range fn.Blocks {
		for _, instr := range b.Instrs {
			for _, op := range instr.Operands(nil) {
				if called, ok := (*op).(*ssa.Function); ok {
					w.reach(called)
				}
			}
			if call, ok := instr.(ssa.CallInstruction); ok && call.Common().IsInvoke() {
				w.invoke(call.Common())
			}
		}
	}
}

// invoke reaches the method on every type that can stand behind the interface.
func (w *callWalk) invoke(call *ssa.CallCommon) {
	if w.invoked[call.Method] {
		return
	}
	w.invoked[call.Method] = true
	// An embedded interface keeps one method object, so its own declaration
	// decides which types qualify.
	iface, ok := call.Method.Signature().Recv().Type().Underlying().(*types.Interface)
	if !ok {
		return
	}
	for _, t := range w.implementers[call.Method.Name()] {
		if !types.Implements(t, iface) {
			continue
		}
		if sel := w.prog.MethodSets.MethodSet(t).Lookup(call.Method.Pkg(), call.Method.Name()); sel != nil {
			w.reach(w.prog.MethodValue(sel))
		}
	}
}

// implementersByMethod lists the concrete types the program holds in
// interfaces under each method name they have.
func implementersByMethod(prog *ssa.Program, res *rta.Result) map[string][]types.Type {
	out := map[string][]types.Type{}
	for _, t := range res.RuntimeTypes.Keys() {
		if types.IsInterface(t) {
			continue
		}
		methods := prog.MethodSets.MethodSet(t)
		for i := range methods.Len() {
			name := methods.At(i).Obj().Name()
			out[name] = append(out[name], t)
		}
	}
	return out
}

package failclosed

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const checkpointDir = "internal/hitl"

// approvalCardsDeliverTheirAnswer requires production code that opens an
// approval card to wait for its answer: the function that opens it, a function
// it calls directly, or a caller in the same package calls WaitForCheckpoint.
// A longer path to a wait is another card's. A card opened without a wait
// leaves the blocked agent acting on a result the person has not decided.
func approvalCardsDeliverTheirAnswer(r *invariants.Run) {
	scope := r.TypedPackage(checkpointDir).Types.Scope()
	wait, ok := scope.Lookup("WaitForCheckpoint").(*types.Func)
	if !ok {
		r.Fatalf("%s.WaitForCheckpoint is not a function", checkpointDir)
	}
	opened := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if pkg.Types == wait.Pkg() {
			continue
		}
		calls := map[*types.Func][]*types.Func{}
		openers := map[*types.Func]*ast.CallExpr{}
		files := map[*types.Func]string{}
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, isFunc := decl.(*ast.FuncDecl)
				if !isFunc || fn.Body == nil {
					continue
				}
				caller, isObj := pkg.Info.Defs[fn.Name].(*types.Func)
				if !isObj {
					continue
				}
				files[caller] = pkg.Files[i].Rel
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, isCall := n.(*ast.CallExpr)
					if !isCall {
						return true
					}
					callee, isFn := typeutil.Callee(pkg.Info, call).(*types.Func)
					if !isFn {
						return true
					}
					calls[caller] = append(calls[caller], callee)
					if callee.Name() == "RequestCheckpoint" {
						openers[caller] = call
					}
					return true
				})
			}
		}
		opened += len(openers)
		waits := waitingFunctions(calls, wait)
		for opener, call := range openers {
			key := files[opener] + ":" + opener.Name()
			settles := slices.ContainsFunc(calls[opener], func(callee *types.Func) bool { return slices.Contains(calls[callee], wait) })
			if !waits[opener] && !settles && !r.Exempt(key) {
				r.ReportAt(call.Pos(), "%s opens an approval card and nothing in its package waits for the answer", key)
			}
		}
	}
	r.Expect(opened, "production functions that open an approval card")
}

// waitingFunctions are the functions that call wait and everything they call.
func waitingFunctions(calls map[*types.Func][]*types.Func, wait *types.Func) map[*types.Func]bool {
	covered := map[*types.Func]bool{}
	var cover func(*types.Func)
	cover = func(fn *types.Func) {
		if covered[fn] {
			return
		}
		covered[fn] = true
		for _, callee := range calls[fn] {
			cover(callee)
		}
	}
	for caller, callees := range calls {
		if slices.Contains(callees, wait) {
			cover(caller)
		}
	}
	return covered
}

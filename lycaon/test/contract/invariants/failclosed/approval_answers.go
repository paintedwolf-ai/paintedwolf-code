package failclosed

import (
	"go/ast"
	"go/types"
	"slices"

	"golang.org/x/tools/go/types/typeutil"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	checkpointDir    = "internal/hitl"
	approvalStateDir = "internal/session/approvalstate"
)

// approvalCardsDeliverTheirAnswer requires production code that opens an
// approval card to wait for its answer: the function that opens it, a function
// it calls directly, or a caller in the same package calls WaitForCheckpoint
// (directly or through a direct waiting helper). A longer path to a wait is
// another card's. A card opened without a wait leaves the blocked agent acting
// on a result the person has not decided.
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
			id := invariants.ID{Call: "check", Finding: "violation", Key: key}
			if !waits[opener] && !settles && !r.Exempt(id) {
				r.ReportAt(call.Pos(), id, "%s opens an approval card and nothing in its package waits for the answer", key)
			}
		}
	}
	r.Expect(opened, "production functions that open an approval card")
}

// waitingFunctions are the functions that call wait directly, functions that
// call a direct waiter, and everything those functions call.
func waitingFunctions(calls map[*types.Func][]*types.Func, wait *types.Func) map[*types.Func]bool {
	direct := map[*types.Func]bool{}
	for caller, callees := range calls {
		if slices.Contains(callees, wait) {
			direct[caller] = true
		}
	}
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
		if direct[caller] || slices.ContainsFunc(callees, func(callee *types.Func) bool { return direct[callee] }) {
			cover(caller)
		}
	}
	return covered
}

// checkpointRegistrationsEndFromStoredState requires production code that
// clears a pending checkpoint registration with FinishCheckpoint to have read
// the checkpoint's stored state via PollCheckpoint in the same function (or a
// direct helper in the same package). A waiter or closure that leaves without
// reading the card's end must never clear the registration.
func checkpointRegistrationsEndFromStoredState(r *invariants.Run) {
	gatePkg := r.TypedPackage(approvalStateDir)
	askGateObj := gatePkg.Types.Scope().Lookup("AskGate")
	if askGateObj == nil {
		r.Fatalf("%s.AskGate not found", approvalStateDir)
	}
	askGateIface, ok := askGateObj.Type().Underlying().(*types.Interface)
	if !ok {
		r.Fatalf("%s.AskGate is not an interface", approvalStateDir)
	}
	hasFinish := false
	for i := range askGateIface.NumMethods() {
		if askGateIface.Method(i).Name() == "FinishCheckpoint" {
			hasFinish = true
			break
		}
	}
	if !hasFinish {
		r.Fatalf("%s.AskGate has no FinishCheckpoint method", approvalStateDir)
	}

	cleared := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if pkg.Types == gatePkg.Types {
			continue
		}
		calls := map[*types.Func][]*types.Func{}
		pollers := map[*types.Func]bool{}
		for _, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, isFunc := decl.(*ast.FuncDecl)
				if !isFunc || fn.Body == nil {
					continue
				}
				caller, isObj := pkg.Info.Defs[fn.Name].(*types.Func)
				if !isObj {
					continue
				}
				directCalls := collectDirectBodyCalls(pkg.Info, fn.Body)
				calls[caller] = directCalls
				if slices.ContainsFunc(directCalls, func(c *types.Func) bool { return c.Name() == "PollCheckpoint" }) {
					pollers[caller] = true
				}
			}
		}
		readsState := func(directCalls []*types.Func) bool {
			return slices.ContainsFunc(directCalls, func(c *types.Func) bool {
				return c.Name() == "PollCheckpoint" || pollers[c]
			})
		}
		for i, file := range pkg.Syntax() {
			rel := pkg.Files[i].Rel
			for _, decl := range file.Decls {
				fn, isFunc := decl.(*ast.FuncDecl)
				if !isFunc || fn.Body == nil {
					continue
				}
				caller, isObj := pkg.Info.Defs[fn.Name].(*types.Func)
				if !isObj {
					continue
				}
				key := rel + ":" + caller.Name()
				if finishCalls := findDirectCallsByName(pkg.Info, fn.Body, "FinishCheckpoint"); len(finishCalls) > 0 {
					cleared++
					id := invariants.ID{Call: "check", Finding: "violation", Key: key}
					if !readsState(calls[caller]) && !r.Exempt(id) {
						r.ReportAt(finishCalls[0].Pos(), id, "%s clears a checkpoint registration without reading its stored state via PollCheckpoint", key)
					}
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					lit, isLit := n.(*ast.FuncLit)
					if !isLit || lit.Body == nil {
						return true
					}
					finishCalls := findDirectCallsByName(pkg.Info, lit.Body, "FinishCheckpoint")
					if len(finishCalls) == 0 {
						return true
					}
					cleared++
					litCalls := collectDirectBodyCalls(pkg.Info, lit.Body)
					id := invariants.ID{Call: "check", Finding: "violation", Key: key}
					if !readsState(litCalls) && !r.Exempt(id) {
						r.ReportAt(finishCalls[0].Pos(), id, "%s closure clears a checkpoint registration without reading its stored state via PollCheckpoint", key)
					}
					return true
				})
			}
		}
	}
	r.Expect(cleared, "production functions that clear a checkpoint registration")
}

// collectDirectBodyCalls returns functions called directly inside body,
// stopping at nested function literals so closures are inspected on their own.
func collectDirectBodyCalls(info *types.Info, body *ast.BlockStmt) []*types.Func {
	var out []*types.Func
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		call, isCall := n.(*ast.CallExpr)
		if !isCall {
			return true
		}
		if callee, isFn := typeutil.Callee(info, call).(*types.Func); isFn {
			out = append(out, callee)
		}
		return true
	})
	return out
}

// findDirectCallsByName returns direct call expressions to name inside body,
// stopping at nested function literals.
func findDirectCallsByName(info *types.Info, body *ast.BlockStmt, name string) []*ast.CallExpr {
	var out []*ast.CallExpr
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		call, isCall := n.(*ast.CallExpr)
		if !isCall {
			return true
		}
		if callee, isFn := typeutil.Callee(info, call).(*types.Func); isFn && callee.Name() == name {
			out = append(out, call)
		}
		return true
	})
	return out
}

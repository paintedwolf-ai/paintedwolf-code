package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	commandEvaluatorDir = "internal/commandprogram"
	commandDispatchDir  = "internal/tools/native/command"
	invocationDir       = "internal/invocation"
)

var commandSettlement = []invariants.Invariant{{
	Name:  "command-redirects-publish-through-settlement",
	Claim: "Redirects publish during settlement so unfinished commands cannot publish effects.",
	Anchors: []invariants.Anchor{
		invariants.Decl(commandEvaluatorDir, "StagedOutput.Publish"),
		invariants.Func(commandEvaluatorDir, "stagedRedirect.finish"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/evaluate_redirect.go:stagedRedirect.finish", Reason: "publishes staged redirects during settlement"},
	},
	Check: func(r *invariants.Run) {
		requireCommandMethodBoundary(r, commandEvaluatorDir, "StagedOutput", "Publish", commandEvaluatorDir, "stagedRedirect.finish")
	},
}, {
	Name:  "command-abandon-errors-are-retained",
	Claim: "Withholding an output can fail to record its result, so callers must handle that error.",
	Anchors: []invariants.Anchor{
		invariants.Decl(commandEvaluatorDir, "StagedOutput.Abandon"),
		invariants.Decl("internal/tools", "CommandOutputWrite.Abandon"),
	},
	Check: checkAbandonErrors,
}, {
	Name:  "command-child-receipts-settle-through-dispatcher",
	Claim: "The dispatcher settles child receipts so every child result follows the same lifecycle.",
	Anchors: []invariants.Anchor{
		invariants.Func(invocationDir, "SQLRecorder.SettleChild"),
		invariants.Func(commandDispatchDir, "ProgramDispatcher.settleWith"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/program_dispatch.go:ProgramDispatcher.settleWith", Reason: "records child settlement through the dispatcher"},
	},
	Check: func(r *invariants.Run) {
		requireCommandMethodBoundary(r, invocationDir, "SQLRecorder", "SettleChild", commandDispatchDir, "ProgramDispatcher.settleWith")
	},
}, {
	Name:  "command-publication-includes-host-decision",
	Claim: "Child receipts and the evaluator decide publication from the same call outcome.",
	Anchors: []invariants.Anchor{
		invariants.Func(commandEvaluatorDir, "CallOutcome.Settlement"),
		invariants.Func(commandEvaluatorDir, "frame.settle"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/call_outcome.go:CallOutcome.Settlement", Reason: "projects the host stop and publication decision into the receipt"},
	},
	Check: checkCommandPublication,
}}

func checkCommandPublication(r *invariants.Run) {
	contract := r.TypedPackage("internal/toolcontract").Types.Scope()
	field := func(record, name string) types.Object {
		obj, _, _ := types.LookupFieldOrMethod(contract.Lookup(record).Type(), true, nil, name)
		return obj
	}
	eligible := field("ProducerResult", "PublicationEligible")
	publish := field("ProgramChildSettlement", "OutputPublishable")
	stop := field("ProgramChildSettlement", "HostStopCode")

	evalPkg := r.TypedPackage(commandEvaluatorDir)
	outcomeType := evalPkg.Types.Scope().Lookup("CallOutcome").Type()
	outputPublishableMethod, _, _ := types.LookupFieldOrMethod(outcomeType, true, nil, "OutputPublishable")
	controlMethod, _, _ := types.LookupFieldOrMethod(outcomeType, true, nil, "Control")

	// Collect all functions in commandEvaluatorDir and build the call graph
	// starting at frame.settle (stopping at CallOutcome.OutputPublishable and
	// CallOutcome.Control) so helper bypasses cannot read Producer.PublicationEligible.
	evalFuncs := map[types.Object]*ast.FuncDecl{}
	var settleObj types.Object
	var settleDecl *ast.FuncDecl
	var settleSite string
	for _, f := range evalPkg.Files {
		for _, decl := range f.Syntax().Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil {
				continue
			}
			obj := evalPkg.Info.Defs[fn.Name]
			if obj != nil {
				evalFuncs[obj] = fn
			}
			if invariants.FuncName(fn) == "frame.settle" {
				settleObj = obj
				settleDecl = fn
				settleSite = commandSite(f, fn.Name.Pos())
			}
		}
	}
	reachableFromSettle := map[types.Object]bool{}
	usesCheckedDecision := false
	if settleObj != nil && settleDecl != nil {
		queue := []types.Object{settleObj}
		reachableFromSettle[settleObj] = true
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			fn := evalFuncs[cur]
			if fn == nil || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var callee types.Object
				switch fun := ast.Unparen(call.Fun).(type) {
				case *ast.Ident:
					callee = evalPkg.Info.Uses[fun]
				case *ast.SelectorExpr:
					if sel := evalPkg.Info.Selections[fun]; sel != nil {
						callee = sel.Obj()
					} else {
						callee = evalPkg.Info.Uses[fun.Sel]
					}
				}
				if callee == nil {
					return true
				}
				if callee == outputPublishableMethod {
					usesCheckedDecision = true
					return true
				}
				if callee == controlMethod {
					return true
				}
				if _, ok := evalFuncs[callee]; ok && !reachableFromSettle[callee] && takesCallOutcome(callee, outcomeType) {
					reachableFromSettle[callee] = true
					queue = append(queue, callee)
				}
				return true
			})
		}
	}
	if settleDecl != nil && !usesCheckedDecision {
		r.ReportAt(settleDecl.Name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: settleSite}, "frame.settle must decide publication through CallOutcome.OutputPublishable")
	}

	for _, pkg := range r.TypedPackages(commandEvaluatorDir, commandDispatchDir) {
		for _, f := range pkg.Files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				switch pkg.Info.Uses[id] {
				case eligible:
					fn := f.EnclosingFunc(id.Pos())
					if fn == nil || f.Dir != commandEvaluatorDir {
						return true
					}
					fnObj := pkg.Info.Defs[fn.Name]
					if !reachableFromSettle[fnObj] {
						return true
					}
				case publish, stop:
				default:
					return true
				}
				r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, id.Pos())}, "use the call outcome instead of %s during settlement", id.Name)
				return true
			})
		}
	}
}

func takesCallOutcome(obj types.Object, outcomeType types.Type) bool {
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return false
	}
	matchesOutcome := func(t types.Type) bool {
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		return types.Identical(t, outcomeType)
	}
	if recv := sig.Recv(); recv != nil && matchesOutcome(recv.Type()) {
		return true
	}
	params := sig.Params()
	for i := range params.Len() {
		if matchesOutcome(params.At(i).Type()) {
			return true
		}
	}
	return false
}

func requireCommandMethodBoundary(r *invariants.Run, declaringDir, typeName, methodName, scopeDir, boundary string) {
	declaring := r.TypedPackage(declaringDir)
	receiver := declaring.Types.Scope().Lookup(typeName).Type()
	method, _, _ := types.LookupFieldOrMethod(receiver, true, nil, methodName)
	for _, pkg := range r.TypedPackages(scopeDir) {
		for _, f := range pkg.Files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != methodName {
					return true
				}
				selection := pkg.Info.Selections[sel]
				// The typed signature also catches method values and narrowed interfaces.
				if selection == nil || selection.Kind() == types.FieldVal || !types.Identical(selection.Obj().Type(), method.Type()) {
					return true
				}
				r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, sel.Pos())}, "%s.%s must be reached through %s", typeName, methodName, boundary)
				return true
			})
		}
	}
}

func checkAbandonErrors(r *invariants.Run) {
	output := r.TypedPackage(commandEvaluatorDir).Types.Scope().Lookup("StagedOutput").Type().Underlying().(*types.Interface)
	write := r.TypedPackage("internal/tools").Types.Scope().Lookup("CommandOutputWrite").Type()
	abandon, _, _ := types.LookupFieldOrMethod(write, true, nil, "Abandon")
	for _, pkg := range r.TypedPackages(commandEvaluatorDir, "internal/tools") {
		for _, f := range pkg.Files {
			check := func(expr ast.Expr) {
				call, ok := ast.Unparen(expr).(*ast.CallExpr)
				if !ok {
					return
				}
				sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Abandon" {
					return
				}
				use := pkg.Info.Selections[sel]
				if use != nil && (use.Obj() == abandon || types.Implements(use.Recv(), output)) {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, call.Pos())}, "retain the error from withholding command output")
				}
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch stmt := n.(type) {
				case *ast.ExprStmt:
					check(stmt.X)
				case *ast.DeferStmt:
					check(stmt.Call)
				case *ast.GoStmt:
					check(stmt.Call)
				case *ast.AssignStmt:
					for i, rhs := range stmt.Rhs {
						if id, ok := stmt.Lhs[i].(*ast.Ident); ok && id.Name == "_" {
							check(rhs)
						}
					}
				case *ast.ValueSpec:
					for i, value := range stmt.Values {
						if stmt.Names[i].Name == "_" {
							check(value)
						}
					}
				}
				return true
			})
		}
	}
}

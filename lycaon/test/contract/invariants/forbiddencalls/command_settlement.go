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
		{Key: "internal/commandprogram/evaluate_redirect.go:stagedRedirect.finish", Reason: "publishes staged redirects during settlement"},
	},
	Check: func(r *invariants.Run) {
		requireCommandMethodBoundary(r, commandEvaluatorDir, "StagedOutput", "Publish", commandEvaluatorDir, "stagedRedirect.finish")
	},
}, {
	Name:  "command-child-receipts-settle-through-dispatcher",
	Claim: "The dispatcher settles child receipts so every child result follows the same lifecycle.",
	Anchors: []invariants.Anchor{
		invariants.Func(invocationDir, "SQLRecorder.SettleChild"),
		invariants.Func(commandDispatchDir, "ProgramDispatcher.settleWith"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/tools/native/command/program_dispatch.go:ProgramDispatcher.settleWith", Reason: "records child settlement through the dispatcher"},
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
		{Key: "internal/commandprogram/call_outcome.go:CallOutcome.Settlement", Reason: "projects the host stop and publication decision into the receipt"},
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
					if fn == nil || f.Dir != commandEvaluatorDir || invariants.FuncName(fn) != "frame.settle" {
						return true
					}
				case publish, stop:
				default:
					return true
				}
				r.ReportAt(id.Pos(), commandSite(f, id.Pos()), "use the call outcome instead of %s during settlement", id.Name)
				return true
			})
		}
	}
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
				r.ReportAt(sel.Pos(), commandSite(f, sel.Pos()), "%s.%s must be reached through %s", typeName, methodName, boundary)
				return true
			})
		}
	}
}

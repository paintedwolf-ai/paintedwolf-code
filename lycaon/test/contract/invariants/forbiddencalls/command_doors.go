package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const toolsPkg = "github.com/lycaon/lycaon/internal/tools"

var commandExternalStartPkgs = []string{
	"github.com/lycaon/lycaon/internal/exec",
	"os/exec",
}

var commandExternalStartTargets = []invariants.Identity{
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "StartPipelineAsync"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "RunPipeline"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "PrepareCommand"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "StartPrepared"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "StartPreparedWith"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "StartPTY"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "StartInOwnGroup"},
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "StartDescriptorHelper"},
	{Pkg: "os/exec", Name: "Command"},
	{Pkg: "os/exec", Name: "CommandContext"},
}

var commandReadCreditTargets = []invariants.Identity{
	{Pkg: toolsPkg, Recv: "EditorDocuments", Name: "RememberAgentRead"},
	{Pkg: toolsPkg, Recv: "EditorDocuments", Name: "RememberAgentReadSpans"},
	{Pkg: toolsPkg, Recv: "EditorDocuments", Name: "RememberAgentReadBytes"},
}

var commandDoors = []invariants.Invariant{{
	Name:    "command-session-database-proof-owner",
	Anchors: []invariants.Anchor{invariants.Func("internal/toolcontract", "BoundDatabaseBatch"), invariants.Func("internal/toolhost", "databaseOperation")},
	Check: func(r *invariants.Run) {
		const owner = "github.com/lycaon/lycaon/internal/toolcontract"
		references := 0
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			if !f.Imports(owner) {
				continue
			}
			if f.DotImports(owner) {
				r.Report("%s dot imports the command evidence owner", f.Rel)
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if fn := f.EnclosingFunc(ref.Pos); f.Dir == "internal/toolhost" && fn != nil && invariants.FuncName(fn) == "databaseOperation" {
					references++
					return
				}
				r.ReportAt(ref.Pos, "a session database batch requires the authorized database owner")
			}, invariants.Identity{Pkg: owner, Name: "BoundDatabaseBatch"})
		}
		r.Expect(references, "session database evidence inside databaseOperation")
	},
}, {
	Name:    "command-managed-operand-routing",
	Anchors: []invariants.Anchor{invariants.Decl("internal/commandprogram", "OperandRouting.DeviceOperand"), invariants.Func("internal/commandprogram", "frame.dispatch")},
	Check: func(r *invariants.Run) {
		requireCommandMethodBoundary(r, "internal/commandprogram", "OperandRouting", "DeviceOperand", "internal/commandprogram", "frame.dispatch")
	},
}, {
	// BB10 I11: external process starts in internal/tools/native/command route
	// exclusively through ExternalStages.Launch so launch-input verification,
	// confinement, and policy gates cannot be bypassed by a second dispatch path.
	Name: "command-external-starts-through-launch-door",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/tools/native/command", "ExternalStages.Launch"),
		invariants.Func("internal/exec", "StartPipelineAsync"),
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/tools/native/command") {
			for _, pkg := range commandExternalStartPkgs {
				if f.DotImports(pkg) {
					r.Report("%s dot-imports %s: external process starts must route through ExternalStages.Launch", f.Rel, pkg)
				}
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if fn := f.EnclosingFunc(ref.Pos); fn != nil && invariants.FuncName(fn) == "ExternalStages.Launch" {
					return
				}
				r.Report("%s uses %s outside ExternalStages.Launch: external process starts must route through ExternalStages.Launch",
					f.Site(ref.Pos), ref.Object)
			}, commandExternalStartTargets...)
		}
	},
}, {
	// BB10 I13: Portable Command evaluator and runtime packages never credit
	// editor read bases directly; only the delivery helpers may grant read credit.
	Name: "command-read-credit-through-delivery-bridge",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/tools", "RememberCommandSourceDelivery"),
		invariants.Decl("internal/tools", "EditorDocuments"),
	},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages("internal/commandprogram", "internal/tools/native/command") {
			for _, f := range pkg.Files {
				r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
					r.Report("%s calls %s directly: Portable Command read credit must route through the tools delivery helpers",
						f.Site(ref.Pos), ref.Object)
				}, commandReadCreditTargets...)
			}
		}
	},
}, {
	// CT14: Portable Command dispatch never invokes native write/tool handlers directly
	// around Executor.InvokeNative, and production promptloop wires EvaluateNativeRules
	// into ToolContext.Effects so project rules govern reached native operations.
	Name: "native-effects-through-invoke-native-and-rule-evaluator",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolexecution", "Executor.InvokeNative"),
		invariants.Decl("internal/tools", "InvocationEffects"),
	},
	Check: func(r *invariants.Run) {
		var invokeNativeCalls int
		for _, pkg := range r.TypedPackages("internal/tools/native/command") {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					ts := pkg.Info.Selections[sel]
					if ts == nil {
						return true
					}
					fn, ok := ts.Obj().(*types.Func)
					if !ok {
						return true
					}
					switch fn.FullName() {
					case "(github.com/lycaon/lycaon/internal/tools/native/command.NativeExecutor).InvokeNative",
						"(*github.com/lycaon/lycaon/internal/toolexecution.Executor).InvokeNative":
						invokeNativeCalls++
					case "(*github.com/lycaon/lycaon/internal/tools/native.WriteTool).Execute",
						"(*github.com/lycaon/lycaon/internal/tools.Registry).Invoke":
						r.Report("%s calls %s directly: native command effects must route through Executor.InvokeNative",
							f.Site(sel.Pos()), fn.FullName())
					}
					return true
				})
			}
		}
		r.Expect(invokeNativeCalls, "internal/tools/native/command InvokeNative calls")

		var wiredRuleEvaluators int
		for _, pkg := range r.TypedPackages("internal/coordinator/promptloop") {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					assign, ok := n.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for i, lhs := range assign.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "EvaluateNativeRules" {
							continue
						}
						if ts := pkg.Info.Selections[sel]; ts != nil && ts.Obj().Pkg() != nil && ts.Obj().Pkg().Path() == toolsPkg {
							if i < len(assign.Rhs) {
								if ident, ok := assign.Rhs[i].(*ast.Ident); ok && ident.Name == "nil" {
									r.Report("%s assigns nil to ToolContext.Effects.EvaluateNativeRules", f.Site(assign.Pos()))
									continue
								}
							}
							wiredRuleEvaluators++
						}
					}
					return true
				})
			}
		}
		r.Expect(wiredRuleEvaluators, "internal/coordinator/promptloop EvaluateNativeRules wirings")

		var invokedRuleEvaluators int
		for _, pkg := range r.TypedPackages("internal/toolexecution") {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "EvaluateNativeRules" {
						return true
					}
					if ts := pkg.Info.Selections[sel]; ts != nil && ts.Obj().Pkg() != nil && ts.Obj().Pkg().Path() == toolsPkg {
						invokedRuleEvaluators++
					}
					return true
				})
			}
		}
		r.Expect(invokedRuleEvaluators, "internal/toolexecution EvaluateNativeRules invocations")
	},
}}

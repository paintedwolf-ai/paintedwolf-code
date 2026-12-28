package forbiddencalls

import (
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
	// BB10 I11: external process starts in internal/tools/native/command route
	// exclusively through ExternalStages.Launch so launch-input verification,
	// confinement, and policy gates cannot be bypassed by a second dispatch path.
	Name:  "command-external-starts-through-launch-door",
	Claim: "BB10 I11: external process starts in internal/tools/native/command route exclusively through ExternalStages.Launch so launch-input verification, confinement, and policy gates cannot be bypassed by a second dispatch path.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/tools/native/command", "ExternalStages.Launch"),
		invariants.Func("internal/exec", "StartPipelineAsync"),
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/tools/native/command") {
			for _, pkg := range commandExternalStartPkgs {
				if f.DotImports(pkg) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s dot-imports %s: external process starts must route through ExternalStages.Launch", f.Rel, pkg)
				}
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if fn := f.EnclosingFunc(ref.Pos); fn != nil && invariants.FuncName(fn) == "ExternalStages.Launch" {
					return
				}
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s uses %s outside ExternalStages.Launch: external process starts must route through ExternalStages.Launch",
					f.Site(ref.Pos), ref.Object)
			}, commandExternalStartTargets...)
		}
	},
}, {
	// BB10 I13: Portable Command evaluator and runtime packages never credit
	// editor read bases directly; only the delivery helpers may grant read credit.
	Name:  "command-read-credit-through-delivery-bridge",
	Claim: "BB10 I13: Portable Command evaluator and runtime packages never credit editor read bases directly; only the delivery helpers may grant read credit.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/tools", "RememberCommandSourceDelivery"),
		invariants.Decl("internal/tools", "EditorDocuments"),
	},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages("internal/commandprogram", "internal/tools/native/command") {
			for _, f := range pkg.Files {
				r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s calls %s directly: Portable Command read credit must route through the tools delivery helpers",
						f.Site(ref.Pos), ref.Object)
				}, commandReadCreditTargets...)
			}
		}
	},
}}

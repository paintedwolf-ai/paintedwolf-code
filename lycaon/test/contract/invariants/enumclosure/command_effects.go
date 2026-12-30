package enumclosure

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Every declared effect class has a bit of its own that the full set carries
// and the projection names, so no class can be missing from what the agent is
// offered or told.
var commandEffectClassesRule = invariants.Invariant{
	Name:  "command-effect-classes-are-in-the-full-set",
	Claim: "Each command effect has one bit in the full set and projects back to its class.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolcontract", "CommandEffectClass"),
		invariants.Func("internal/toolcontract", "AllCommandEffects"),
	},
	Check: func(r *invariants.Run) {
		catalog, err := toolcontract.LanguageV1()
		r.Must(err)
		r.Expect(len(catalog.Commands), "commands to bind")
		spec := catalog.Commands[0]
		def, err := toolcontract.CatalogCommandOperation(spec, catalog.Language.Limits)
		r.Must(err)
		call := toolcontract.OperationInvocation{
			Kind: toolcontract.ProgramChildInvocation, Identity: toolcontract.ExecutionIdentity{ProgramID: "p", NodeID: "n", ExecutionID: "e"},
			ActorID: "actor", SessionID: "s", Scope: toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
			SourceUnitID: "source", Span: toolcontract.SourceSpan{Line: 1, Column: 1}, CatalogDigest: toolcontract.LanguageCatalogDigest(),
		}
		all := toolcontract.AllCommandEffects()
		seen := map[toolcontract.CommandEffects]string{}
		for value, c := range stringEnumValues(r, "internal/toolcontract", "CommandEffectClass") {
			name := c.Name()
			class := toolcontract.CommandEffectClass(value)
			set, err := toolcontract.NewCommandEffects(class)
			if err != nil {
				r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s: %v", name, err)
				continue
			}
			if other, taken := seen[set]; taken {
				r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s and %s share one bit", name, other)
			}
			seen[set] = name
			// Catalog help adds no effects of its own apart from reading.
			bound, err := toolcontract.BindHelp(def, call, spec.Name, &set)
			if err != nil || bound.Effects() != set {
				r.ReportAt(c.Pos(), invariants.ID{Call: "bind", Finding: "child", Key: name}, "binding child effect %s produced %v: %v", name, bound.Effects(), err)
			}
			if !all.Allows(set) || (all &^ set).Allows(all) {
				r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s is not an effect of its own in the full set", name)
			}
			if got := set.Classes(); !slices.Equal(got, []toolcontract.CommandEffectClass{class}) {
				r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s is projected as %v", name, got)
			}
		}
	},
}

// A set written as a number leaves out every class declared after it.
var commandEffectSetsRule = invariants.Invariant{
	Name:  "command-effect-sets-come-from-the-class-table",
	Claim: "Numeric effect sets cannot track newly declared command effects.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolcontract", "CommandEffects"),
		invariants.Func("internal/toolcontract", "NewCommandEffects"),
	},
	Check: func(r *invariants.Run) {
		set := r.TypedPackage("internal/toolcontract").Types.Scope().Lookup("CommandEffects").Type()
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || len(call.Args) != 1 {
						return true
					}
					target := pkg.Info.Types[call.Fun]
					if target.IsType() && types.Identical(target.Type, set) && pkg.Info.Types[call.Args[0]].Value != nil {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "writes an effect set as a number; build it with NewCommandEffects or AllCommandEffects")
					}
					return true
				})
			}
		}
	},
}

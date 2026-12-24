package enumclosure

import (
	"go/ast"
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Every declared effect class has a bit of its own that the full set carries
// and the projection names, so no class can be missing from what the agent is
// offered or told.
var commandEffectClassesRule = invariants.Invariant{
	Name: "command-effect-classes-are-in-the-full-set",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolcontract", "CommandEffectClass"),
		invariants.Func("internal/toolcontract", "AllCommandEffects"),
	},
	Check: func(r *invariants.Run) {
		all := toolcontract.AllCommandEffects()
		seen := map[toolcontract.CommandEffects]string{}
		for value, name := range stringEnumValues(r, "internal/toolcontract", "CommandEffectClass") {
			class := toolcontract.CommandEffectClass(value)
			set, err := toolcontract.NewCommandEffects(class)
			if err != nil {
				r.Report("%s: %v", name, err)
				continue
			}
			if other, taken := seen[set]; taken {
				r.Report("%s and %s share one bit", name, other)
			}
			seen[set] = name
			if !all.Allows(set) || (all &^ set).Allows(all) {
				r.Report("%s is not an effect of its own in the full set", name)
			}
			if got := set.Classes(); !slices.Equal(got, []toolcontract.CommandEffectClass{class}) {
				r.Report("%s is projected as %v", name, got)
			}
		}
	},
}

// A set written as a number leaves out every class declared after it.
var commandEffectSetsRule = invariants.Invariant{
	Name: "command-effect-sets-come-from-the-class-table",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolcontract", "CommandEffects"),
		invariants.Func("internal/toolcontract", "NewCommandEffects"),
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 1 {
					return true
				}
				name := call.Fun
				if sel, ok := name.(*ast.SelectorExpr); ok {
					name = sel.Sel
				}
				id, ok := name.(*ast.Ident)
				if _, literal := call.Args[0].(*ast.BasicLit); ok && literal && id.Name == "CommandEffects" {
					r.ReportAt(call.Pos(), "writes an effect set as a number; build it with NewCommandEffects or AllCommandEffects")
				}
				return true
			})
		}
	},
}

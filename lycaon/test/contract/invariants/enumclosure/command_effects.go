package enumclosure

import (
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

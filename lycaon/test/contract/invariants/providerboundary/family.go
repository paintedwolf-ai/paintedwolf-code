// Package providerboundary holds the invariants that keep model and provider
// identity branching inside provider adapters, prevent adapter metadata from
// leaking into loop-read structs, and forbid model or provider branching in
// shipped rules and templates.
package providerboundary

import "github.com/lycaon/lycaon/test/contract/invariants"

const (
	packsDir              = "lycaon/config/packs"
	portablePackDir       = "lycaon/config/oar-portable-pack"
	adapterPkgPrefix      = "internal/llm/providers"
	providerKindPkgPrefix = "internal/llm/providerkind"
)

// Family is the provider-boundary invariant table.
var Family = invariants.Family{
	Name: "provider-boundary",
	Invariants: []invariants.Invariant{
		{
			Name:  "model-and-provider-identity-stays-in-adapters",
			Claim: "Model and provider identity stays in adapters.",
			Anchors: []invariants.Anchor{
				invariants.Package("internal/llm"),
			},
			Check: checkGoIdentityReads,
		},
		{
			Name:  "adapter-fields-stay-out-of-loop-structs",
			Claim: "Adapter fields stay out of loop structs.",
			Anchors: []invariants.Anchor{
				invariants.Package("internal/coordinator/promptloop"),
				invariants.Dir("lycaon/" + adapterPkgPrefix),
			},
			Check: checkAdapterWritesToLoopStructs,
		},
		{
			Name:  "rules-and-templates-do-not-branch-on-model-or-provider",
			Claim: "Rules and templates do not branch on model or provider.",
			Anchors: []invariants.Anchor{
				invariants.Dir(packsDir),
			},
			Check: checkYAMLAndTemplates,
		},
	},
}

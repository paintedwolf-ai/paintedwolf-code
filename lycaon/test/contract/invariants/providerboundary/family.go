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
			Claim: "Code outside the provider adapters does not branch on a model or provider name.",
			Anchors: []invariants.Anchor{
				invariants.Package("internal/llm"),
			},
			Check: checkGoIdentityReads,
		},
		{
			Name:  "adapter-fields-stay-out-of-loop-structs",
			Claim: "Provider adapters do not pass a model tier, family, size or locality to the agent loop.",
			Anchors: []invariants.Anchor{
				invariants.Package("internal/coordinator/promptloop"),
				invariants.Dir("lycaon/" + adapterPkgPrefix),
			},
			Check: checkAdapterWritesToLoopStructs,
		},
		{
			Name:  "rules-and-templates-do-not-branch-on-model-or-provider",
			Claim: "Shipped rules and templates treat every model and provider the same.",
			Anchors: []invariants.Anchor{
				invariants.Dir(packsDir),
			},
			Check: checkYAMLAndTemplates,
		},
	},
}

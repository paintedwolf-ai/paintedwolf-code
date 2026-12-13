// Package providerboundary holds the invariants that keep model and provider
// identity branching inside provider adapters, prevent adapter metadata from
// leaking into loop-read structs, forbid model or provider branching in
// shipped rules and templates, and forbid provider-kind literals in Den
// outside generated catalog files.
package providerboundary

import "github.com/lycaon/lycaon/test/contract/invariants"

const (
	providersCatalogPath     = "lycaon/config/packs/painted-wolf/platform/host/providers.yaml"
	providerKindsCatalogPath = "lycaon/config/packs/painted-wolf/platform/host/provider-kinds.yaml"
	providerHelpersPath      = "internal/llm/provider_helpers.go"
	packsDir                 = "lycaon/config/packs"
	portablePackDir          = "lycaon/config/oar-portable-pack"
	denSrcDir                = "lycaon-den/src"
	adapterPkgPrefix         = "internal/llm/providers"
)

// Family is the provider-boundary invariant table.
var Family = invariants.Family{
	Name: "provider-boundary",
	Invariants: []invariants.Invariant{
		{
			Name: "model-and-provider-identity-stays-in-adapters",
			Anchors: []invariants.Anchor{
				invariants.Package("internal/llm"),
			},
			Check: checkGoIdentityReads,
		},
		{
			Name: "adapter-fields-stay-out-of-loop-structs",
			Anchors: []invariants.Anchor{
				invariants.Package("internal/coordinator/promptloop"),
				invariants.Dir("lycaon/" + adapterPkgPrefix),
			},
			Check: checkAdapterWritesToLoopStructs,
		},
		{
			Name: "rules-and-templates-do-not-branch-on-model-or-provider",
			Anchors: []invariants.Anchor{
				invariants.Dir(packsDir),
			},
			Check: checkYAMLAndTemplates,
		},
		{
			Name: "den-names-no-provider-kind-literal",
			Anchors: []invariants.Anchor{
				invariants.File(providersCatalogPath),
				invariants.Dir(denSrcDir),
			},
			Check: checkDenProviderKindLiterals,
		},
	},
}

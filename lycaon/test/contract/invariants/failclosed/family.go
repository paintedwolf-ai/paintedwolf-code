// Package failclosed holds the invariants that keep a security decision closed
// when one of its inputs is absent, unset, undeclared or loaded from an
// overlay: the decision takes the restrictive reading, a principal's state is
// never shared under an empty identity, and an overlay never loosens a floor.
package failclosed

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the fail-closed rule table.
var Family = invariants.Family{Name: "fail-closed", Invariants: []invariants.Invariant{
	{
		Name:    "restrictive-vocabularies-decide-on-effective-values",
		Anchors: []invariants.Anchor{invariants.Dir(vocabDir)},
		Exempt: []invariants.Exemption{
			{Key: "internal/llm/mock_provider.go:isMockUserPrompt", Reason: "the scripted test provider picks which row it answers by the row's provenance and grants nothing"},
			{Key: "pkg/api/message_provenance.go:NormalizeMessageProvenance", Reason: "fills an absent origin, authority or tier from the message's role and origin before any decision reads it; every role and origin without a declared default gets the unknown tier and authority"},
		},
		Check: restrictiveVocabulariesDecideOnEffectiveValues,
	},
	{
		Name:    "identity-keys-refuse-empty-parts",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + identityKeyDir)},
		Check:   identityKeysRefuseEmptyParts,
	},
	{
		Name:    "security-overlays-only-tighten",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + securityOverlayDir)},
		Check:   securityOverlaysOnlyTighten,
	},
}}

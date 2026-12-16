// Package failclosed holds the invariants that keep a security decision closed
// when one of its inputs is absent, unset, undeclared or loaded from an
// overlay: the decision takes the restrictive reading, a principal's state is
// never shared under an empty identity, and an overlay never loosens a floor.
package failclosed

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the fail-closed rule table.
var Family = invariants.Family{Name: "fail-closed", NeedsTypes: true, Invariants: []invariants.Invariant{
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
		Exempt: []invariants.Exemption{
			{Key: "cmd/codegen-credential-names", Reason: "the generator compares its output to the bundled catalog in check mode and never takes a host file as input to that catalog"},
			{Key: "cmd/codegen-policy-codes", Reason: "the generated guidance registry supplies declarations alongside bundled approval outcomes and retired codes. Check mode compares both emitted files. No host file overlays an approval rule."},
			{Key: "internal/authzcontext", Reason: "the host file is the module checkout's own copy of the bundled audit catalog, read in place of the embedded one in a source checkout; nothing layers over it"},
			{Key: "internal/layeredfs/privategit", Reason: "reads the bundled git-config allowlist alone to sanitize host repository config files; nothing overlays the allowlist"},
			{Key: "internal/releasecontract", Reason: "reads approval outcomes from two independent release snapshots to compare historical receipts. Neither snapshot supplies runtime authority or overlays the other"},
			{Key: "internal/sandbox", Reason: "the sandbox profile is read from the bundled catalog alone; the host file reads are the filesystem survey of attached roots"},
			{Key: "internal/scan/catalog", Reason: "the scanner catalog chooses which installed scanners run, not an approval floor; the user layer is the person's own device choice and the project layer can only enable, through its trust gate"},
			{Key: "internal/secretmatch", Reason: "secret patterns load from the bundled layer alone: no production caller builds a host-directory layer, so the host file reads in the layer reader never run outside tests"},
			{Key: "internal/settings", Reason: "approval rules are the person's own device and project policy, chosen in Settings, not a bundled security floor"},
		},
		Check: securityOverlaysOnlyTighten,
	},
}}

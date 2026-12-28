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
		Claim:   "A decision on a vocabulary that declares a restrictive value sees only declared values: every switch on such a value, comparison of one with a constant, and map lookup keyed by one reads it through its generated Effective method, which turns an unset, retired or undeclared value into the restrictive one. Equality between two values is identity, not a decision, and is left alone.",
		Anchors: []invariants.Anchor{invariants.Dir(vocabDir)},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "internal/llm/mock_provider.go:isMockUserPrompt", Reason: "the scripted test provider picks which row it answers by the row's provenance and grants nothing"},
			{Call: "check", Finding: "violation", Key: "pkg/api/message_provenance.go:NormalizeMessageProvenance", Reason: "fills an absent origin, authority or tier from the message's role and origin before any decision reads it; every role and origin without a declared default gets the unknown tier and authority"},
		},
		Check: restrictiveVocabulariesDecideOnEffectiveValues,
	},
	{
		Name:    "identity-keys-refuse-empty-parts",
		Claim:   "Grant, approval, coalescing and ledger state is held under an identity key, and the key's type is what selects the constructors: every function that returns one builds it from identitykey.Of, its methods or another such function. Outside the identitykey package nothing converts a value to the key type or names a non-empty key constant, so no constructor can fall back to a shared bucket, and no call of Of discards the refusal of an empty part.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + identityKeyDir)},
		Check:   identityKeysRefuseEmptyParts,
	},
	{
		Name:    "binding-identities-refuse-unknown-providers",
		Claim:   "bindingIdentitiesRefuseUnknownProviders requires every direct production call to ToolMeta.BindingIdentity to consume or propagate its (id, known) result.",
		Anchors: []invariants.Anchor{invariants.Decl("internal/tools", "ToolMeta.BindingIdentity")},
		Check:   bindingIdentitiesRefuseUnknownProviders,
	},
	{
		Name:    "security-overlays-only-tighten",
		Claim:   "Security overlays only tighten.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + securityOverlayDir)},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "cmd/codegen-credential-names/main.go:run:CredentialNames", Reason: "check mode compares generated output with the bundled catalog"},
			{Call: "check", Finding: "violation", Key: "cmd/codegen-credential-names/main.go:render:CredentialNames", Reason: "the generated header names the catalog source"},
			{Call: "check", Finding: "violation", Key: "cmd/codegen-policy-codes/main.go:stockOutcomes:ApprovalOutcomeCodes", Reason: "the generator reads only embedded approval outcomes"},
			{Call: "check", Finding: "violation", Key: "internal/authzcontext/audit_config.go:LoadAuditConfig:Audit", Reason: "a source checkout supplies its own copy of the audit catalog"},
			{Call: "check", Finding: "violation", Key: "internal/detectionpack/action_semantics.go:readBundledActionSemantics:DetectionActionSemantics", Reason: "only the bundled document supplies endpoints and the base mappings for AddNew"},
			{Call: "check", Finding: "violation", Key: "internal/detectionpack/key_material.go:bundledFloorPack:DetectionPacksDir", Reason: "only bundled pack files supply the credential floor and every load warning rejects the pack"},
			{Call: "check", Finding: "violation", Key: "internal/confine/refusal_watch.go:bundledHarmlessRefusals:HarmlessRefusals", Reason: "only the bundled document decides which refusals go unreported"},
			{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/config_sanitize.go:privateGitConfigAllowlist:PrivateGitConfig", Reason: "the bundled allowlist filters repository configuration"},
			{Call: "check", Finding: "violation", Key: "internal/releasecontract/policy_receipts.go:receiptCodes:ApprovalOutcomeCodes", Reason: "the release comparison reads independent snapshots"},
			{Call: "check", Finding: "violation", Key: "internal/sandbox/config.go:LoadConfig:SandboxProfile", Reason: "attached root surveys do not contribute policy"},
			{Call: "check", Finding: "violation", Key: "internal/scan/catalog/scanner_catalog.go:LoadScannerCatalog:ScannerCatalog", Reason: "device settings select installed scanners and trusted projects may only enable them"},
			{Call: "check", Finding: "violation", Key: "internal/sensitivepath/sensitivepath.go:Bundled:AskTriggerPathsDir", Reason: "the constructor stores a path for Load to merge by catalog ID"},
			{Call: "check", Finding: "violation", Key: "internal/settings/approvals.go:bundledApprovalConfig:SecurityApprovals", Reason: "device and project approval preferences override the shipped defaults"},
		},
		Check: securityOverlaysOnlyTighten,
	},
}}

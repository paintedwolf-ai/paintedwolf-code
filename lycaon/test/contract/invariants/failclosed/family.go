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
		Name:    "binding-identities-refuse-unknown-providers",
		Anchors: []invariants.Anchor{invariants.Decl("internal/tools", "ToolMeta.BindingIdentity")},
		Check:   bindingIdentitiesRefuseUnknownProviders,
	},
	{
		Name:    "security-overlays-only-tighten",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + securityOverlayDir)},
		Exempt: []invariants.Exemption{
			{Key: "cmd/codegen-credential-names/main.go:run:CredentialNames", Reason: "check mode compares generated output with the bundled catalog"},
			{Key: "cmd/codegen-credential-names/main.go:render:CredentialNames", Reason: "the generated header names the catalog source"},
			{Key: "cmd/codegen-policy-codes/main.go:stockOutcomes:ApprovalOutcomeCodes", Reason: "the generator reads only embedded approval outcomes"},
			{Key: "internal/authzcontext/audit_config.go:LoadAuditConfig:Audit", Reason: "a source checkout supplies its own copy of the audit catalog"},
			{Key: "internal/detectionpack/action_semantics.go:readBundledActionSemantics:DetectionActionSemantics", Reason: "only the bundled document supplies endpoints and the base mappings for AddNew"},
			{Key: "internal/detectionpack/key_material.go:bundledFloorPack:DetectionPacksDir", Reason: "only bundled pack files supply the credential floor and every load warning rejects the pack"},
			{Key: "internal/confine/refusal_watch.go:bundledHarmlessRefusals:HarmlessRefusals", Reason: "only the bundled document decides which refusals go unreported"},
			{Key: "internal/layeredfs/privategit/config_sanitize.go:privateGitConfigAllowlist:PrivateGitConfig", Reason: "the bundled allowlist filters repository configuration"},
			{Key: "internal/releasecontract/policy_receipts.go:receiptCodes:ApprovalOutcomeCodes", Reason: "the release comparison reads independent snapshots"},
			{Key: "internal/sandbox/config.go:LoadConfig:SandboxProfile", Reason: "attached root surveys do not contribute policy"},
			{Key: "internal/scan/catalog/scanner_catalog.go:LoadScannerCatalog:ScannerCatalog", Reason: "device settings select installed scanners and trusted projects may only enable them"},
			{Key: "internal/sensitivepath/sensitivepath.go:Bundled:AskTriggerPathsDir", Reason: "the constructor stores a path for Load to merge by catalog ID"},
			{Key: "internal/settings/approvals.go:bundledApprovalConfig:SecurityApprovals", Reason: "device and project approval preferences override the shipped defaults"},
		},
		Check: securityOverlaysOnlyTighten,
	},
	{
		Name:    "stored-row-readers-keep-decode-errors",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + dbDir)},
		Exempt: []invariants.Exemption{
			{Key: "cmd/lycaon-debug/decide_export.go:export", Reason: "pre-existing debug exporter site tracked for follow-up outside PR #4132"},
			{Key: "cmd/lycaon-debug/decide_export_compaction.go:compactionCandidates", Reason: "pre-existing debug exporter site tracked for follow-up outside PR #4132"},
			{Key: "cmd/lycaon-debug/decide_export_recovery_labels.go:toolCallsOf", Reason: "pre-existing debug exporter site tracked for follow-up outside PR #4132"},
			{Key: "internal/authzcontext/store.go:scanContextRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/authzcontext/store.go:scanEventRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/project/worktrees/inventory.go:checkoutFromRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/project/worktrees/usage.go:SummarizeChatRepoUsages", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/scan/finding_history.go:FixedFindingsSince", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/scan/metadata.go:scanMetadata", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/scan/store_rows.go:codeScanFromRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/session/store/sql_compaction.go:readCompactionView", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/session/store/sql_transcript_write.go:updateMessageSQL", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Key: "internal/sourcesnapshot/read.go:load", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
		},
		Check: storedRowReadersKeepDecodeErrors,
	},
}}

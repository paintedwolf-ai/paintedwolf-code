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
		Claim:   "A decision on a restrictive vocabulary treats an unset or undeclared value as the restrictive one.",
		Anchors: []invariants.Anchor{invariants.Dir(vocabDir)},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "internal/llm/mock_provider.go:isMockUserPrompt", Reason: "the scripted test provider picks which row it answers by the row's provenance and grants nothing"},
			{Call: "check", Finding: "violation", Key: "pkg/api/message_provenance.go:NormalizeMessageProvenance", Reason: "fills an absent origin, authority or tier from the message's role and origin before any decision reads it; every role and origin without a declared default gets the unknown tier and authority"},
		},
		Check: restrictiveVocabulariesDecideOnEffectiveValues,
	},
	{
		Name:    "identity-keys-refuse-empty-parts",
		Claim:   "State held under an identity key is never shared because part of the identity was empty.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + identityKeyDir)},
		Check:   identityKeysRefuseEmptyParts,
	},
	{
		Name:    "binding-identities-refuse-unknown-providers",
		Claim:   "A tool with an unknown provider never receives a binding identity.",
		Anchors: []invariants.Anchor{invariants.Decl("internal/tools", "ToolMeta.BindingIdentity")},
		Check:   bindingIdentitiesRefuseUnknownProviders,
	},
	{
		Name:  "installed-commands-have-one-reading",
		Claim: "A rule about a program or its subcommand holds however the installed program is called.",
		Anchors: []invariants.Anchor{
			invariants.Decl(commandProgramDir, "InstalledCommands"),
			invariants.Decl(commandProgramDir, "ResolveCommand"),
			invariants.Decl(approvalRuleDir, "ApprovalRule"),
			invariants.Decl("internal/toolcontract", "ExecutionStage"),
		},
		Check: installedCommandsHaveOneReading,
	},
	{
		Name:    "record-readers-can-report-gaps",
		Claim:   "Every coordination record reader carries a gap channel so no reader can drop a row silently.",
		Anchors: []invariants.Anchor{invariants.Package(coordinationRecordsDir)},
		Check:   recordReadersCanReportGaps,
	},
	{
		Name:    "security-overlays-only-tighten",
		Claim:   "Overlay files can tighten a security catalog but never loosen it.",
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
			{Call: "check", Finding: "violation", Key: "internal/settings/approvals_validate.go:bundledApprovalConfig:SecurityApprovals", Reason: "device and project approval preferences override the shipped defaults"},
		},
		Check: securityOverlaysOnlyTighten,
	},
	{
		Name:    "approval-cards-deliver-their-answer",
		Claim:   "Every production function that opens an approval card waits for its answer via WaitForCheckpoint.",
		Anchors: []invariants.Anchor{invariants.Func("internal/hitl", "WaitForCheckpoint")},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "internal/api/harness_approval.go:handleHarnessToolApprovalCheckpoint", Reason: "the test harness opens a card with no agent call behind it"},
			{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/approval_checkpoints_fixtures.go:RequestExplicitAPIApprovalCheckpoint", Reason: "the fixture hands its open card to the contract test that answers it"},
		},
		Check: approvalCardsDeliverTheirAnswer,
	},
	{
		Name:    "credential-places-have-one-list",
		Claim:   "Go code takes the folders that hold credentials from the catalog, so no executor refuses them by a list of its own.",
		Anchors: []invariants.Anchor{invariants.File(credentialFiles), invariants.Func("internal/protectedpath", "IsCredentialFile")},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "internal/portablepython/service.go:<package>", Reason: "names what a program is stopped at when no card would ask; a use that asks is never stopped by it"},
		},
		Check: credentialPlacesHaveOneList,
	},
	{
		Name:    "checkpoint-registrations-end-from-stored-state",
		Claim:   "Every production function clearing a pending checkpoint registration reads stored state via PollCheckpoint first.",
		Anchors: []invariants.Anchor{invariants.Decl("internal/session/approvalstate", "AskGate.FinishCheckpoint")},
		Check:   checkpointRegistrationsEndFromStoredState,
	},
	{
		Name:    "stored-row-readers-keep-decode-errors",
		Claim:   "Stored row readers propagate decode failures.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + dbDir)},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "cmd/lycaon-debug/decide_export.go:export", Reason: "pre-existing debug exporter site tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "cmd/lycaon-debug/decide_export_compaction.go:compactionCandidates", Reason: "pre-existing debug exporter site tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "cmd/lycaon-debug/decide_export_recovery_labels.go:toolCallsOf", Reason: "pre-existing debug exporter site tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/authzcontext/store.go:scanContextRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/authzcontext/store.go:scanEventRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/project/worktrees/inventory.go:checkoutFromRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/project/worktrees/usage.go:SummarizeChatRepoUsages", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/scan/finding_history.go:FixedFindingsSince", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/scan/metadata.go:scanMetadata", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/scan/store_rows.go:codeScanFromRow", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/session/store/sql_compaction.go:readCompactionView", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
			{Call: "check", Finding: "violation", Key: "internal/session/store/sql_transcript_write.go:updateMessageSQL", Reason: "pre-existing row reader tracked for follow-up outside PR #4132"},
		},
		Check: storedRowReadersKeepDecodeErrors,
	}, {
		Name:    "symbolsearch-incomplete-follows-gaps",
		Claim:   "A search result derives whether it is incomplete from its coverage gaps, so a partial result always names what was not covered.",
		Anchors: []invariants.Anchor{invariants.Decl(symbolSearchDir, "Result.Incomplete")},
		Check:   symbolsearchIncompleteFollowsGaps,
	}, {
		Name:  "stream-screening-says-whether-it-was-cut",
		Claim: "Every screening of captured output says whether its input was cut, so the start of a secret at the cut is held back.",
		Anchors: []invariants.Anchor{
			invariants.Decl(secretMatchDir, "StreamPolicy"),
			invariants.Decl(captureProjectionDir, "StreamOptions"),
		},
		Exempt: []invariants.Exemption{
			{Call: "check", Finding: "violation", Key: "internal/bgprocess/output_command.go:(*Output).screenWindow", Reason: "the end of a running program's output is open, not cut: a prompt that waits for input has to stay readable, and only the output rows hold back a managed value that may have begun"},
		},
		Check: streamScreeningSaysWhetherItWasCut,
	},
}}

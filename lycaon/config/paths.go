package config

import (
	"strings"
)

// Bundled configuration paths shared by their consumers.
const (
	// StockPacks is the shipped extension-pack namespace.
	StockPacks Rel = "packs/painted-wolf"
	// StockMeta is the stock suite manifest.
	StockMeta = StockPacks + "/meta.yaml"

	// Platform pack.
	Platform            = StockPacks + "/platform"
	PlatformManifest    = Platform + "/" + PackManifestName
	PlatformHost        = Platform + "/host"
	PlatformAgents      = Platform + "/agents"
	PlatformPrompts     = PlatformAgents + "/prompts"
	PlatformGuidance    = Platform + "/guidance"
	PlatformPolicy      = Platform + "/policy"
	PlatformTools       = Platform + "/tools"
	NativeTools         = PlatformTools + "/native-tools.yaml"
	NativeOperations    = PlatformTools + "/native-operations.yaml"
	RecordRelations     = PlatformTools + "/record-relations.yaml"
	ConditionKinds      = PlatformTools + "/condition-kinds.yaml"
	ToolSchemasDir      = PlatformTools + "/schemas"
	ToolProfilesDir     = PlatformTools + "/profiles"
	PlatformShared      = Platform + "/shared"
	SharedPartials      = PlatformShared + "/partials"
	SharedArchetypes    = PlatformShared + "/archetypes"
	PlatformFlows       = Platform + "/workflows"
	PlatformApprovals   = Platform + "/approvals"
	EvidenceKinds       = PlatformGuidance + "/evidence-kinds.yaml"
	WorkspacePythonText = PlatformGuidance + "/enrich/workspace-python-errors.yaml"
	GateFeedbackDir     = PlatformGuidance + "/gate-feedback"
	GateFeedbackTmplDir = Platform + "/guidance/gate-feedback-templates"
	SharedIntake        = PlatformShared + "/intake"
	SharedWorkflowDiag  = PlatformShared + "/workflow-diagnostics"

	// CapabilityRequestFields holds the capability_request field schemas tools share.
	CapabilityRequestFields = PlatformTools + "/capability-request-fields.yaml"
	// WireBodyFields names the tool-result fields that carry body text.
	WireBodyFields = PlatformTools + "/wire-body-fields.yaml"
	// SkillHostResources renders the host-resource header of a gated skill.
	SkillHostResources = PlatformHost + "/skill-host-resources.md"

	// Platform host shells — operator YAML each subsystem reads by a fixed path.
	Providers           = PlatformHost + "/providers.yaml"
	ProviderKinds       = PlatformHost + "/provider-kinds.yaml"
	CredentialStoreRead = PlatformHost + "/credential-store-read.yaml"
	PricingSources      = PlatformHost + "/pricing-sources.yaml"
	ModelPolicy         = PlatformHost + "/model-policy.yaml"
	Compaction          = PlatformHost + "/compaction.yaml"
	ComposePolicy       = PlatformHost + "/compose-policy.yaml"
	CoordinatorFlow     = PlatformHost + "/coordinator-flow.yaml"
	VerdictMembers      = PlatformHost + "/verdict-members.yaml"
	ContentAuthority    = PlatformHost + "/content-authority.yaml"
	DesignKitUsage      = PlatformHost + "/design-kit-usage.yaml"
	SecretUsage         = PlatformHost + "/secret-usage.yaml"
	CoordinatorSurface  = PlatformHost + "/coordinator-surfaces.yaml"
	Decisions           = PlatformHost + "/decisions.yaml"
	DecisionRelease     = PlatformHost + "/decision-release.json"
	DecisionHeads       = PlatformHost + "/decision-heads.json"
	SurfaceProfiles     = PlatformHost + "/surface-profiles.yaml"
	DistroMCP           = PlatformHost + "/distro-mcp.yaml"
	MCPRecipes          = PlatformHost + "/mcp-recipes.yaml"
	HostResources       = PlatformHost + "/host-resources.yaml"
	PathScopes          = PlatformHost + "/path-scopes.yaml"
	PythonExamples      = PlatformHost + "/python-examples.yaml"
	TaughtExamples      = PlatformHost + "/taught-examples.yaml"
	PolicyPassages      = PlatformHost + "/policy-passages.yaml"
	PythonGuidance      = PlatformHost + "/python-guidance.yaml"
	UserPath            = PlatformHost + "/user-path.yaml"
	PromptBudgets       = PlatformHost + "/prompt-budgets.yaml"
	ReaderFacts         = PlatformHost + "/reader-facts.yaml"
	PolicyVocabulary    = PlatformHost + "/policy-vocabulary.yaml"
	RetiredPolicyCodes  = PlatformHost + "/retired-policy-codes.yaml"
	RenderBudgets       = PlatformHost + "/render-budgets.yaml"
	SourceParsing       = PlatformHost + "/source-parsing.yaml"
	SessionLimits       = PlatformHost + "/session.yaml"
	SessionPostures     = PlatformHost + "/session-postures.yaml"
	StackRegistryDocs   = PlatformHost + "/stack-registry-docs.yaml"
	Workers             = PlatformHost + "/workers.yaml"
	AgentToolProfiles   = PlatformHost + "/agent-tool-profiles.yaml"
	DisclosurePolicy    = PlatformHost + "/disclosure-policy.yaml"
	ModelContextWindow  = PlatformHost + "/model-context-windows.yaml"
	Review              = PlatformHost + "/review.yaml"
	FileBriefing        = PlatformHost + "/file-briefing.yaml"
	ReaderFreeTemplates = PlatformHost + "/reader-free-templates.yaml"
	AnchorsDir          = PlatformHost + "/anchors"
	AnchorCatalog       = AnchorsDir + "/catalog.yaml"
	OARProfile          = AnchorsDir + "/oar-profile.yaml"
	PostureRulesDir     = PlatformHost + "/posture-rules"
	SecretPatternsDir   = PlatformHost + "/secret-patterns"
	UserNoticesDir      = PlatformHost + "/user-notices"
	ClientNoticesDir    = PlatformHost + "/client-notices"

	// Security pack.
	SecurityHost             = StockPacks + "/security/host"
	SecurityApprovals        = SecurityHost + "/approvals.yaml"
	ApprovalOutcomeCodes     = SecurityHost + "/approval-outcome-codes.yaml"
	SandboxProfile           = SecurityHost + "/sandbox.yaml"
	ScannerCatalog           = SecurityHost + "/scanner-catalog.yaml"
	DetectionPacksDir        = SecurityHost + "/detection-packs"
	DetectionPackUpstreamDir = SecurityHost + "/detection-pack-upstream"
	DetectionActionSemantics = SecurityHost + "/detection-action-semantics.yaml"
	DetectionApprovalCorpus  = SecurityHost + "/detection-approval-corpus.yaml"
	Grounding                = SecurityHost + "/grounding.yaml"
	ProgressGatedTools       = SecurityHost + "/progress-gated-tools.yaml"
	ConsequenceBandPaths     = SecurityHost + "/consequence-band.yaml"
	AskTriggerPathsDir       = SecurityHost + "/ask-triggers"
	SecretMintDir            = SecurityHost + "/secret-mint"
	SecretMintDefaults       = SecretMintDir + "/defaults.yaml"
	SecretMintAssignments    = SecretMintDir + "/mint-assignments.yaml"
	SecretMintFixtures       = SecretMintDir + "/fixtures.yaml"
	SecretMintProvenance     = SecretMintDir + "/zxcvbn-provenance.yaml"
	SecretMintVendorDir      = SecretMintDir + "/vendor"
	Audit                    = SecurityHost + "/audit.yaml"
	PackageExecutionManagers = SecurityHost + "/package-execution-managers.yaml"
	// PackageRegistries lists the public package registries per language.
	PackageRegistries = SecurityHost + "/package-registries.yaml"
	// SecretPlaceholders lists documented example credentials the outbound
	// screen never treats as a secret.
	SecretPlaceholders = SecurityHost + "/secret-placeholders.yaml"
	// CredentialFiles lists the project file globs that hold credentials.
	CredentialFiles = SecurityHost + "/credential-files.yaml"
	// SecretOCRConfusions lists character equivalence classes tolerated when
	// screening OCR-recognized text for secrets.
	SecretOCRConfusions = SecurityHost + "/secret-ocr-confusions.yaml"
	// CredentialNames names the fields and URL query parameters whose values
	// are credentials.
	CredentialNames = SecurityHost + "/credential-names.yaml"
	// PrivateGitConfig is the allowlist of source config keys a worker's
	// private Git repository keeps.
	PrivateGitConfig = SecurityHost + "/private-git-config.yaml"
	// HarmlessRefusals lists sandbox refusals that programs ignore.
	HarmlessRefusals = SecurityHost + "/harmless-refusals.yaml"

	// Web-research pack.
	WebResearchHost      = StockPacks + "/web-research/host"
	WebResearchProviders = WebResearchHost + "/web-research-providers.yaml"
	WebResearchLimits    = WebResearchHost + "/web-research-limits.yaml"

	// Runtime scanners — engine wiring rather than pack content.
	// SourceScope bounds what the source plane reads from a project root.
	SourceScope Rel = "runtime/source/scope.yaml"
	// SourceDirectoryPriority orders catalog discovery and names the trees a
	// recursive expansion leaves closed, without excluding paths.
	SourceDirectoryPriority Rel = "runtime/source/directory-priority.yaml"
	// GrammarSupport declares product support for registered grammars.
	GrammarSupport Rel = "runtime/source/grammars.yaml"

	ScannersDir          Rel = "runtime/scanners"
	BundledScanners          = ScannersDir + "/bundled-manifest.yaml"
	ScannerGates             = ScannersDir + "/gates.yaml"
	OpengrepGates            = ScannersDir + "/opengrep-gates.yaml"
	ScanExcludes             = ScannersDir + "/scan-excludes.yaml"
	DependencyLockfiles      = ScannersDir + "/dependency-lockfiles.yaml"
	ScanHints                = ScannersDir + "/scan-hints.yaml"
	ScanIgnores              = ScannersDir + "/ignores.yaml"
	SecurityScanners         = ScannersDir + "/security-scanners.yaml"
	ScannerRulesDir          = ScannersDir + "/rules"
	SecretRulesDir           = ScannersDir + "/secret-rules"
	KingfisherRulesDir       = SecretRulesDir + "/vendor/kingfisher"
	KingfisherManifest       = KingfisherRulesDir + "/manifest.yaml"
	KingfisherCatalogDir     = KingfisherRulesDir + "/rules"
	ScannerRunner            = ScannersDir + "/runner.yaml"
	ScannersList             = ScannersDir + "/scanners.yaml"

	// Runtime, non-scanner.
	ModelRoleExclusions  Rel = "runtime/model-role-exclusions.yaml"
	ModelFeedExclusions  Rel = "runtime/model-feed-exclusions.yaml"
	SearchGrammar        Rel = "runtime/search/grammar.json"
	StorageDensity       Rel = "runtime/storage/density.yaml"
	StorageDebug         Rel = "runtime/storage/debug.yaml"
	StorageSourceCatalog Rel = "runtime/storage/source-catalog.yaml"
	StorageWorkerBranch  Rel = "runtime/storage/worker-branches.yaml"

	// Runtime fixture.
	FixturesDir Rel = "fixtures"
	MockLLM         = FixturesDir + "/mock_llm.yaml"

	// Implement pack.
	ImplementDefaultSpawn = StockPacks + "/implement/host/implement-default-spawn.yaml"

	// Plan pack.
	PlanBlueprintFields = StockPacks + "/plan/host/plan-blueprint-fields.yaml"
	PlanMilestones      = StockPacks + "/plan/host/plan-milestones.yaml"

	// GitEnginePin is the pinned Git toolchain descriptor.
	GitEnginePin Rel = "gitengine/pin.yaml"

	// OCREnginePin is the pinned Linux text recognition engine descriptor.
	OCREnginePin Rel = "runtime/ocrengine/pin.yaml"

	// Names, not paths — joined onto a discovered directory.
	PackManifestName     = "extension.yaml"
	WorkflowManifestName = "workflow.yaml"
	WorkflowRegistryFile = "registry.yaml"
	PersonaContractFile  = "_persona-contract.yaml"
)

var consumedPackYAMLFiles = map[Rel]struct{}{
	CapabilityRequestFields: {},

	CredentialStoreRead: {},
	EvidenceKinds:       {},
	WorkspacePythonText: {},
	PlatformFlows + "/" + WorkflowRegistryFile: {},
	Providers:                {},
	ProviderKinds:            {},
	PricingSources:           {},
	ModelPolicy:              {},
	Compaction:               {},
	ComposePolicy:            {},
	CoordinatorFlow:          {},
	VerdictMembers:           {},
	ContentAuthority:         {},
	DesignKitUsage:           {},
	SecretUsage:              {},
	CoordinatorSurface:       {},
	Decisions:                {},
	SurfaceProfiles:          {},
	DistroMCP:                {},
	MCPRecipes:               {},
	HostResources:            {},
	PathScopes:               {},
	PythonExamples:           {},
	PolicyPassages:           {},
	PythonGuidance:           {},
	UserPath:                 {},
	PromptBudgets:            {},
	ReaderFacts:              {},
	PolicyVocabulary:         {},
	RetiredPolicyCodes:       {},
	RenderBudgets:            {},
	SourceParsing:            {},
	SessionLimits:            {},
	SessionPostures:          {},
	StackRegistryDocs:        {},
	Workers:                  {},
	AgentToolProfiles:        {},
	DisclosurePolicy:         {},
	ModelContextWindow:       {},
	Review:                   {},
	FileBriefing:             {},
	ReaderFreeTemplates:      {},
	AnchorCatalog:            {},
	OARProfile:               {},
	SecurityApprovals:        {},
	ApprovalOutcomeCodes:     {},
	SandboxProfile:           {},
	ScannerCatalog:           {},
	DetectionActionSemantics: {},
	DetectionApprovalCorpus:  {},
	Grounding:                {},
	ProgressGatedTools:       {},
	ConsequenceBandPaths:     {},
	Audit:                    {},
	PackageExecutionManagers: {},
	PackageRegistries:        {},
	SecretPlaceholders:       {},
	SecretOCRConfusions:      {},
	CredentialFiles:          {},
	CredentialNames:          {},
	PrivateGitConfig:         {},
	HarmlessRefusals:         {},
	WebResearchProviders:     {},
	WebResearchLimits:        {},
	ImplementDefaultSpawn:    {},
	PlanBlueprintFields:      {},
	PlanMilestones:           {},
	SecretMintDefaults:       {},
	SecretMintAssignments:    {},
	SecretMintFixtures:       {},
	SecretMintProvenance:     {},
	TaughtExamples:           {},
	DetectionPackUpstreamDir + "/structured-cloud-actions.yaml": {},
}

var consumedPackYAMLDirs = []Rel{
	PostureRulesDir,
	SecretPatternsDir,
	ClientNoticesDir,
	AskTriggerPathsDir,
}

// ConsumesPackYAML reports whether a fixed-path subsystem consumes path.
func ConsumesPackYAML(path Rel) bool {
	path = Rel(path.String())
	if _, ok := consumedPackYAMLFiles[path]; ok {
		return true
	}
	for _, dir := range consumedPackYAMLDirs {
		if strings.HasPrefix(path.String(), dir.String()+"/") {
			return true
		}
	}
	return false
}

// Pack is the bundled root of a stock pack, e.g. Pack("plan").
func Pack(leaf string) Rel { return StockPacks.Join(leaf) }

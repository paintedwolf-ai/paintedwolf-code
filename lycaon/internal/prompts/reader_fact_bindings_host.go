package prompts

import (
	"slices"

	"github.com/lycaon/lycaon/internal/extpacks"
)

const (
	readerSourceSessionDerive     = "github.com/lycaon/lycaon/internal/session/readerfacts.Derive"
	readerSourceVision            = "github.com/lycaon/lycaon/internal/prompts.publishReaderVision"
	readerSourceBuildFacts        = "github.com/lycaon/lycaon/internal/prompts.buildReaderFacts"
	readerSourceCoordinatorFacts  = "github.com/lycaon/lycaon/internal/prompts.publishCoordinatorReaderFacts"
	readerSourceWorkerFacts       = "github.com/lycaon/lycaon/internal/prompts.publishWorkerReaderFacts"
	readerSourceVisualShow        = "github.com/lycaon/lycaon/internal/prompts.publishVisualShowFacts"
	readerSourceProfileHas        = "github.com/lycaon/lycaon/internal/prompts.publishProfileHasFamily"
	readerSourceProfileCanRequest = "github.com/lycaon/lycaon/internal/prompts.publishProfileCanRequestFamily"
	readerSourceMints             = "github.com/lycaon/lycaon/internal/prompts.publishMintsFamily"
	readerSourceReceiptKind       = "github.com/lycaon/lycaon/internal/prompts.publishReceiptKindFamily"
	readerSourceAgentHasSkill     = "github.com/lycaon/lycaon/internal/prompts.publishAgentHasSkillFamily"
	readerSourceCanRun            = "github.com/lycaon/lycaon/internal/prompts.publishCanRunFamily"
	readerSourceCanRead           = "github.com/lycaon/lycaon/internal/prompts.publishCanReadFamily"
)

var readerBindingSetCache pathCache[*ReaderBindingSet]

// HostReaderBindings returns the validated ReaderBindingSet for eff's effective catalog.
// It resolves once per effective catalog revision; a catalog reload produces a new
// validated view for subsequent requests while in-flight evaluations retain their
// captured view.
func HostReaderBindings(eff *extpacks.EffectiveCatalog) (*ReaderBindingSet, error) {
	if eff == nil {
		var err error
		eff, err = extpacks.CatalogForConsumers()
		if err != nil {
			return nil, err
		}
	}
	return readerBindingSetCache.get(catalogRevisionKey(eff), func(string) (*ReaderBindingSet, error) {
		vocab, err := BuildReaderFactVocabulary(eff)
		if err != nil {
			return nil, err
		}
		return assembleHostReaderBindings(vocab, wiredHostReaderRegistrations())
	})
}

func assembleHostReaderBindings(vocab ReaderFactVocabulary, regs []ReaderBindingRegistration) (*ReaderBindingSet, error) {
	return AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{
		RequireComplete: true,
	})
}

func wiredHostReaderRegistrations() []ReaderBindingRegistration {
	return slices.Concat(
		sessionReaderRegistrations(),
		turnCapabilityReaderRegistrations(),
		profileAndRunnerReaderRegistrations(),
		roleSpecificReaderRegistrations(),
		visualShowReaderRegistrations(),
		familyReaderRegistrations(),
	)
}

func sessionReaderRegistrations() []ReaderBindingRegistration {
	sessionSrc := ReaderFactSource{Symbol: readerSourceSessionDerive, Kind: ReaderSourceSession}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactWebSearchEnabled, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasGit, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasAnyGitRoot, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactOnWorkerBranch, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactWorkerLeg, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactReviewsConfinedWrites, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionMode, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionScratchDir, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactRootCount, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactCommandExternalHidden, sessionSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactCapsVision, ReaderFactSource{Symbol: readerSourceVision, Kind: ReaderSourceSession}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
	}
}

func turnCapabilityReaderRegistrations() []ReaderBindingRegistration {
	buildSrc := ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceDerived}
	catalogSrc := ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceCatalog}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactToolProfile, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceID, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactNativeEditLimitMiB, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactRunnerInlineWaitSeconds, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactRunnerParkSeconds, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactPlanStubHeadings, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactPlanResearchDepths, catalogSrc, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactHasWorkspaceRoots, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactMultiRoot, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCommandExternalShown, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactIsCoordinator, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactExecutionMode, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCommandOnFloor, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactHasFileTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactMoreToolsLoadable, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRecallMayWiden, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanOrient, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSessionRecords, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCoordinationRecords, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanAskUserSecret, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanNameSecretVariable, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanCommandExternalSelector, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanCommandVerify, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestCommandVerify, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanGitRead, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanAnyGitRead, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanGitCommit, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanGitBisect, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanCommandFileSearch, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestGitRead, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestGitCommit, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestGitBisect, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanSpawnImplementer, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanSpawnWorkers, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func profileAndRunnerReaderRegistrations() []ReaderBindingRegistration {
	buildSrc := ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceDerived}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactProfileCommandMutation, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileCommandExternalExec, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileCommandNetworkEgress, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactTokenSessionOwnedProcessControl, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasCodeRewrite, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactPythonResolvesSecrets, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasManagedSecrets, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasPageControls, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasRetrieval, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasScanDrilldown, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasSummarize, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasSurveyRepo, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasTerminalCapture, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileProducesVisual, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProgramLocalListen, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProgramLoopbackConnect, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileCanParkCommand, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasWriteTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileMutationCapable, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactPrivateTmpPrograms, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProgressGatedTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProgressUngatedLifecycleTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerCapabilityRequestTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerDirectIPTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerHostResourcesTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerLocalListenTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerLoopbackConnectTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSecretUseTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSecretVariableTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSecretProcessEnvAdmitted, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSocketTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSocksProxyTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerWriteRootTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckScanDrilldownTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckSurveyTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckWriteTools, buildSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func roleSpecificReaderRegistrations() []ReaderBindingRegistration {
	return slices.Concat(
		roleScopeAndCardRegistrations(),
		roleWorkerOutputRegistrations(),
	)
}

func roleScopeAndCardRegistrations() []ReaderBindingRegistration {
	coordApp := ReaderApplicability{Roles: []string{ReaderRoleCoordinator}}
	workerApp := ReaderApplicability{Roles: []string{ReaderRoleWorker}}
	coordSrc := func(kind ReaderFactSourceKind) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceCoordinatorFacts, Kind: kind}
	}
	workerSrc := func(kind ReaderFactSourceKind) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceWorkerFacts, Kind: kind}
	}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactReadGlobs, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactReadGlobs, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWriteGlobs, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWriteGlobs, workerSrc(ReaderSourceCatalog), workerApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactReadScopeSet, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactReadScopeSet, workerSrc(ReaderSourceCatalog), workerApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactWriteScopeSet, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWriteScopeSet, workerSrc(ReaderSourceCatalog), workerApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactLaneSSyncTools, coordSrc(ReaderSourceDerived), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactLaneSSyncTools, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualReviewCadence, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualReviewCadence, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRequestableCapabilities, coordSrc(ReaderSourceDerived), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRequestableCapabilities, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSurfaceCardLabel, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceCardLabel, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSurfaceCardRule, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceCardRule, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSurfacePublishesText, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfacePublishesText, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func roleWorkerOutputRegistrations() []ReaderBindingRegistration {
	coordApp := ReaderApplicability{Roles: []string{ReaderRoleCoordinator}}
	workerApp := ReaderApplicability{Roles: []string{ReaderRoleWorker}}
	coordSrc := func(kind ReaderFactSourceKind) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceCoordinatorFacts, Kind: kind}
	}
	workerSrc := func(kind ReaderFactSourceKind) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceWorkerFacts, Kind: kind}
	}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactCardMayEdit, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayEdit, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayRun, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayRun, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayDispatch, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayDispatch, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardOnlyTools, coordSrc(ReaderSourceSurface), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardOnlyTools, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactAgentTools, coordSrc(ReaderSourceDerived), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactAgentTools, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWorkerCheckIns, coordSrc(ReaderSourceDerived), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWorkerCheckIns, workerSrc(ReaderSourceDerived), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRejectCodes, coordSrc(ReaderSourceDerived), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRejectCodes, workerSrc(ReaderSourceCatalog), workerApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
	}
}

func visualShowReaderRegistrations() []ReaderBindingRegistration {
	visSrc := ReaderFactSource{Symbol: readerSourceVisualShow, Kind: ReaderSourceDerived}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactVisualShowPage, visSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowTerminal, visSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowNeedsRequest, visSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowTerminalNeedsRequest, visSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowAvailable, visSrc, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func familyReaderRegistrations() []ReaderBindingRegistration {
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderFamilyBinding(ReaderFamilyProfileHas, ReaderFactSource{
			Symbol: readerSourceProfileHas,
			Kind:   ReaderSourceCatalog,
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyProfileCanRequest, ReaderFactSource{
			Symbol: readerSourceProfileCanRequest,
			Kind:   ReaderSourceCatalog,
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyMints, ReaderFactSource{
			Symbol: readerSourceMints,
			Kind:   ReaderSourceDerived,
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderFamilyBinding(ReaderFamilyReceiptKind, ReaderFactSource{
			Symbol: readerSourceReceiptKind,
			Kind:   ReaderSourceCatalog,
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyAgentHasSkill, ReaderFactSource{
			Symbol: readerSourceAgentHasSkill,
			Kind:   ReaderSourceSession,
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderFamilyBinding(ReaderFamilyCanRun, ReaderFactSource{
			Symbol: readerSourceCanRun,
			Kind:   ReaderSourceDerived,
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderFamilyBinding(ReaderFamilyCanRead, ReaderFactSource{
			Symbol: readerSourceCanRead,
			Kind:   ReaderSourceDerived,
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

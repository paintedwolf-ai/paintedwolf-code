package prompts

import (
	"slices"

	"github.com/lycaon/lycaon/internal/extpacks"
)

const (
	readerSourceSessionDerive        = "github.com/lycaon/lycaon/internal/session/readerfacts.Derive"
	readerSourceVision               = "github.com/lycaon/lycaon/internal/prompts.publishReaderVision"
	readerSourceBuildFacts           = "github.com/lycaon/lycaon/internal/prompts.buildReaderFacts"
	readerSourceCoordinatorFacts     = "github.com/lycaon/lycaon/internal/prompts.publishCoordinatorReaderFacts"
	readerSourceWorkerFacts          = "github.com/lycaon/lycaon/internal/prompts.publishWorkerReaderFacts"
	readerSourceVisualShow           = "github.com/lycaon/lycaon/internal/prompts.publishVisualShowFacts"
	readerSourceProfileHas           = "github.com/lycaon/lycaon/internal/prompts.publishProfileHasFamily"
	readerSourceProfileCanRequest    = "github.com/lycaon/lycaon/internal/prompts.publishProfileCanRequestFamily"
	readerSourceMints                = "github.com/lycaon/lycaon/internal/prompts.publishMintsFamily"
	readerSourceReceiptKind          = "github.com/lycaon/lycaon/internal/prompts.publishReceiptKindFamily"
	readerSourceAgentHasSkill        = "github.com/lycaon/lycaon/internal/prompts.publishAgentHasSkillFamily"
	readerSourceCanRun               = "github.com/lycaon/lycaon/internal/prompts.publishCanRunFamily"
	readerConsumerCommandPythonOffer = "github.com/lycaon/lycaon/internal/prompts.Reader.CommandPythonOffer"
	readerAdapterCommandPythonMeta   = "github.com/lycaon/lycaon/internal/tools.ProjectCommandPythonMeta"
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
		HostConsumers:   wiredHostReaderConsumers(),
	})
}

func wiredHostReaderConsumers() []ReaderHostConsumer {
	return []ReaderHostConsumer{
		{
			Symbol:      readerConsumerCommandPythonOffer,
			Adapter:     readerAdapterCommandPythonMeta,
			Facts:       []string{ReaderFactBundledPythonAvailable.Name, ReaderFactBundledPythonPublicImports.Name, ReaderFactPythonResolvesSecrets.Name},
			Description: "Projects bundled Python availability, secret resolution, and public import inventory onto the provider-facing command tool description.",
			Project: func(r Reader) any {
				return r.CommandPythonOffer()
			},
		},
	}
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
	sessionSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceSessionDerive, Kind: ReaderSourceSession, Description: desc}
	}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactWebSearchEnabled, sessionSrc("HostFacts.WebSearch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasGit, sessionSrc("HostFacts.HasGit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasAnyGitRoot, sessionSrc("HostFacts.HasAnyGitRoot || HostFacts.HasGit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactOnWorkerBranch, sessionSrc("HostFacts.OnWorkerBranch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactReviewsConfinedWrites, sessionSrc("HostFacts.ReviewsConfinedWrites"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionMode, sessionSrc("HostFacts.SessionMode"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionScratchDir, sessionSrc("HostFacts.SessionScratchDir"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactRootCount, sessionSrc("HostFacts.RootCount"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactCommandExternalHidden, sessionSrc("HostFacts.CommandExternalHidden"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactCapsVision, ReaderFactSource{Symbol: readerSourceVision, Kind: ReaderSourceSession, Description: "Model vision capability"}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
	}
}

func turnCapabilityReaderRegistrations() []ReaderBindingRegistration {
	buildSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceDerived, Description: desc}
	}
	catalogSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceCatalog, Description: desc}
	}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactToolProfile, catalogSrc("TurnProjection.ProfileID"), allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceID, catalogSrc("TurnProjection.SurfaceID"), allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactNativeEditLimitMiB, catalogSrc("readcaps.MaxMutationBytes >> 20"), allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactRunnerInlineWaitSeconds, catalogSrc("toolcontract.ProgramInlineWait"), allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactRunnerParkSeconds, catalogSrc("toolcontract.ProgramParkThreshold"), allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactHasWorkspaceRoots, buildSrc("HostFacts.RootCount > 0"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactMultiRoot, buildSrc("HostFacts.RootCount > 1"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCommandExternalShown, buildSrc("!HostFacts.CommandExternalHidden"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactIsCoordinator, buildSrc("TurnProjection coordinator scope"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactExecutionMode, buildSrc("defaultExecutionModeForSurface"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCommandOnFloor, buildSrc("Command immediate on floor"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactHasFileTools, buildSrc("RootCount > 0 && hasOfferedProjectFileTool"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactMoreToolsLoadable, buildSrc("len(requestable) > 0"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRecallMayWiden, buildSrc("isCoordinator"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanOrient, buildSrc("pack_board || list_dir offered"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanAskUserSecret, buildSrc("ask_user schema accepts secret"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanNameSecretVariable, buildSrc("secret creation schema accepts variable"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanCommandExternalSelector, buildSrc("ReachCommandExternalExecSelector held"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanCommandVerify, buildSrc("command offered with externalExec"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestCommandVerify, buildSrc("loadable command externalExec"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanGitRead, buildSrc("deriveOfferedGitFacts canGitRead"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanAnyGitRead, buildSrc("deriveOfferedGitFacts canAnyGitRead"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanGitCommit, buildSrc("deriveOfferedGitFacts canGitCommit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanGitBisect, buildSrc("deriveOfferedGitFacts canGitBisect"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestGitRead, buildSrc("deriveLoadableGitFacts canRequestGitRead"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestGitCommit, buildSrc("deriveLoadableGitFacts canRequestGitCommit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanRequestGitBisect, buildSrc("deriveLoadableGitFacts canRequestGitBisect"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanSpawnImplementer, buildSrc("deriveSpawnFactFlags canSpawnImplementer"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanSpawnWebResearch, buildSrc("deriveSpawnFactFlags canSpawnWebResearch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCanSpawnWorkers, buildSrc("deriveSpawnFactFlags canSpawnWorkers"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func profileAndRunnerReaderRegistrations() []ReaderBindingRegistration {
	buildSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceDerived, Description: desc}
	}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactProfileCommandMutation, buildSrc("command.mutation"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileCommandExternalExec, buildSrc("command.externalExec"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileCommandNetworkEgress, buildSrc("command.networkEgress"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasCodeRewrite, buildSrc("code_rewrite or code-rewrite reachable"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactBundledPythonAvailable, buildSrc("command offered && HostFacts.PythonServices.Runtime"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactBundledPythonPublicImports, buildSrc("HostFacts.PythonServices.PublicImports when bundled Python available"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceExplicitZeroDistinct, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactPythonResolvesSecrets, buildSrc("PythonSession.RequestAuthority.ResolvesSecrets"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasManagedSecrets, buildSrc("all nativeSecretTools offered"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasPageControls, buildSrc("hasToolFamily page"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasRetrieval, buildSrc("profileHasRetrievalTool"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasScanDrilldown, buildSrc("profileHasScanDrilldownTools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasSummarize, buildSrc("summarize offered or reachable"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasSurveyRepo, buildSrc("survey_repo offered or repo-map reachable"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasTerminalCapture, buildSrc("command.externalExec"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileCanParkCommand, buildSrc("command schema accepts until_complete"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileHasWriteTools, buildSrc("writeTools or command.mutation"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProfileMutationCapable, buildSrc("toolSetMutationCapable"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProgressGatedTools, buildSrc("progressGatedOfferedTools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactProgressUngatedLifecycleTools, buildSrc("progress.UngatedLifecycleTools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerCapabilityRequestTools, buildSrc("projectedSchemaTools capability_request"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerDirectIPTools, buildSrc("runnerCapabilityTools direct_ip"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerHostResourcesTools, buildSrc("projectedSchemaTools host_resources"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerLocalListenTools, buildSrc("runnerCapabilityTools local_listen"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerLoopbackConnectTools, buildSrc("runnerCapabilityTools loopback_connect"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSecretUseTools, buildSrc("projectedSchemaTools secret_use"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSecretVariableTools, buildSrc("secretVariableReaderFacts"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSecretProcessEnvAdmitted, buildSrc("secretVariableReaderFacts env admitted"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSocketTools, buildSrc("runnerCapabilityTools socket_paths"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerSocksProxyTools, buildSrc("projectedSchemaTools socks_proxy"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRunnerWriteRootTools, buildSrc("runnerCapabilityTools write_root"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckScanDrilldownTools, buildSrc("scanDrilldownToolsForCheck"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckSurveyTools, buildSrc("surveyToolDisplayOrder"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckVerifyTools, buildSrc("verifyToolsForCheck"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolCheckWriteTools, buildSrc("writeTools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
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
	coordSrc := func(kind ReaderFactSourceKind, desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceCoordinatorFacts, Kind: kind, Description: desc}
	}
	workerSrc := func(kind ReaderFactSourceKind, desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceWorkerFacts, Kind: kind, Description: desc}
	}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactReadGlobs, coordSrc(ReaderSourceSurface, "Coordinator path scope read globs"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactReadGlobs, workerSrc(ReaderSourceDerived, "Worker empty read globs"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWriteGlobs, coordSrc(ReaderSourceSurface, "Coordinator path scope write globs"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWriteGlobs, workerSrc(ReaderSourceCatalog, "Worker profile.WriteGlobs"), workerApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactLaneSSyncTools, coordSrc(ReaderSourceDerived, "LaneSyncTools"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactLaneSSyncTools, workerSrc(ReaderSourceDerived, "Worker empty lane sync tools"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualReviewCadence, coordSrc(ReaderSourceSurface, "Coordinator on_request cadence"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualReviewCadence, workerSrc(ReaderSourceDerived, "Worker empty visual cadence"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRequestableCapabilities, coordSrc(ReaderSourceDerived, "Coordinator requestable capability labels"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRequestableCapabilities, workerSrc(ReaderSourceDerived, "Worker requestable capability labels"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSurfaceCardLabel, coordSrc(ReaderSourceSurface, "Surface card label"), coordApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceCardLabel, workerSrc(ReaderSourceDerived, "Worker empty surface card label"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSurfaceCardRule, coordSrc(ReaderSourceSurface, "Surface card rule"), coordApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceCardRule, workerSrc(ReaderSourceDerived, "Worker empty surface card rule"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactSurfacePublishesText, coordSrc(ReaderSourceSurface, "Surface card PublishesText"), coordApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfacePublishesText, workerSrc(ReaderSourceDerived, "Worker false surface publishes text"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func roleWorkerOutputRegistrations() []ReaderBindingRegistration {
	coordApp := ReaderApplicability{Roles: []string{ReaderRoleCoordinator}}
	workerApp := ReaderApplicability{Roles: []string{ReaderRoleWorker}}
	coordSrc := func(kind ReaderFactSourceKind, desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceCoordinatorFacts, Kind: kind, Description: desc}
	}
	workerSrc := func(kind ReaderFactSourceKind, desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceWorkerFacts, Kind: kind, Description: desc}
	}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactCardMayEdit, coordSrc(ReaderSourceSurface, "Surface card MayEdit"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayEdit, workerSrc(ReaderSourceDerived, "Worker false card may edit"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayRun, coordSrc(ReaderSourceSurface, "Surface card MayRun"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayRun, workerSrc(ReaderSourceDerived, "Worker false card may run"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayDispatch, coordSrc(ReaderSourceSurface, "Surface card MayDispatch"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardMayDispatch, workerSrc(ReaderSourceDerived, "Worker false card may dispatch"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardEditDeferred, coordSrc(ReaderSourceSurface, "Surface card EditDeferred"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardEditDeferred, workerSrc(ReaderSourceDerived, "Worker false card edit deferred"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardOnlyTools, coordSrc(ReaderSourceSurface, "Surface card OnlyTools"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCardOnlyTools, workerSrc(ReaderSourceDerived, "Worker empty card only tools"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactAgentTools, coordSrc(ReaderSourceDerived, "Coordinator empty agent tools"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactAgentTools, workerSrc(ReaderSourceDerived, "Worker offered tool arg views"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWorkerCheckIns, coordSrc(ReaderSourceDerived, "Coordinator empty worker check-ins"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactWorkerCheckIns, workerSrc(ReaderSourceDerived, "Worker check-in tool views"), workerApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRejectCodes, coordSrc(ReaderSourceDerived, "Coordinator empty reject codes"), coordApp, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactRejectCodes, workerSrc(ReaderSourceCatalog, "Worker recoverable reject codes"), workerApp, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
	}
}

func visualShowReaderRegistrations() []ReaderBindingRegistration {
	visSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceVisualShow, Kind: ReaderSourceDerived, Description: desc}
	}
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactVisualShowPage, visSrc("Offered page capture tools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowTerminal, visSrc("Offered terminal capture tools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowNeedsRequest, visSrc("Requestable page capture tools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowTerminalNeedsRequest, visSrc("Requestable held terminal capture tools"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactVisualShowAvailable, visSrc("Any visual capture offered or requestable"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

func familyReaderRegistrations() []ReaderBindingRegistration {
	allRoles := ReaderApplicability{AllRoles: true}
	return []ReaderBindingRegistration{
		NewReaderFamilyBinding(ReaderFamilyProfileHas, ReaderFactSource{
			Symbol:      readerSourceProfileHas,
			Kind:        ReaderSourceCatalog,
			Description: "Offered tools in effective catalog",
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyProfileCanRequest, ReaderFactSource{
			Symbol:      readerSourceProfileCanRequest,
			Kind:        ReaderSourceCatalog,
			Description: "Requestable tools in effective catalog",
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyMints, ReaderFactSource{
			Symbol:      readerSourceMints,
			Kind:        ReaderSourceDerived,
			Description: "Mintable evidence kinds for held tools",
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderFamilyBinding(ReaderFamilyReceiptKind, ReaderFactSource{
			Symbol:      readerSourceReceiptKind,
			Kind:        ReaderSourceCatalog,
			Description: "Evidence kind minted per tool in active binding",
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyAgentHasSkill, ReaderFactSource{
			Symbol:      readerSourceAgentHasSkill,
			Kind:        ReaderSourceSession,
			Description: "Active stock skill membership in effective catalog",
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderFamilyBinding(ReaderFamilyCanRun, ReaderFactSource{
			Symbol:      readerSourceCanRun,
			Kind:        ReaderSourceDerived,
			Description: "Command programs reachable on this turn",
		}, allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
	}
}

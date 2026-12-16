package prompts

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

// DeclaredReader constructs a Reader for a shipped profile, agent, or surface
// without a session: one Git root, web search on, and the declared tools.
func DeclaredReader(catalog *extpacks.EffectiveCatalog, scopeID string) (Reader, error) {
	profiles, err := declaredToolProfiles(catalog)
	if err != nil {
		return Reader{}, err
	}
	if catalog == nil {
		if catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return Reader{}, err
		}
	}
	scopeID = strings.TrimSpace(scopeID)
	profileID := ""
	surfaceID := ""
	switch {
	case scopeID == "" || scopeID == CoordinatorProfileID:
		profileID = CoordinatorProfileID
	case hasProfileID(profiles, scopeID):
		profileID = scopeID
	case IsCoordinatorSurfaceID(scopeID):
		profileID = CoordinatorProfileID
		surfaceID = scopeID
	default:
		agents, loadErr := agentdef.LoadEffectiveWithCatalog(catalog)
		if loadErr != nil {
			return Reader{}, fmt.Errorf("load effective agents for reader scope %q: %w", scopeID, loadErr)
		}
		for _, a := range agents {
			if a.ID == scopeID {
				if candidate := strings.TrimSpace(a.ToolProfile); hasProfileID(profiles, candidate) {
					profileID = candidate
				}
				break
			}
		}
		if profileID == "" {
			return Reader{}, fmt.Errorf("unknown reader scope %q", scopeID)
		}
	}
	schemas, _ := loadToolSchemaCached(catalog)
	var spawnAllowlist []string
	if profileID == CoordinatorProfileID {
		spawnAllowlist = spawn.AmbientAllowedAgents()
	}
	return NewReader(HostFacts{
		Catalog:        catalog,
		Profiles:       profiles,
		Schemas:        schemas,
		RootCount:      1,
		HasGit:         true,
		WebSearch:      true,
		SpawnAllowlist: spawnAllowlist,
	}, TurnProjection{ProfileID: profileID, SurfaceID: surfaceID, Declared: true})
}

func declaredToolProfiles(catalog *extpacks.EffectiveCatalog) ([]sandbox.ToolProfile, error) {
	if catalog == nil {
		var err error
		if catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return nil, err
		}
	}
	profiles, err := toolProfilesCache.get(catalogRevisionKey(catalog), func(string) ([]sandbox.ToolProfile, error) {
		return sandbox.LoadToolProfilesWithCatalog(catalog)
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(profiles), nil
}

func hasProfileID(profiles []sandbox.ToolProfile, id string) bool {
	for _, p := range profiles {
		if p.ID == id {
			return true
		}
	}
	return false
}

// IsProjectFileTool reports whether name is a project-file read/write/search
// tool or command, excluding non-file tools such as secret_list, terminal_open,
// and page_open.
func IsProjectFileTool(name string) bool {
	name = strings.TrimSpace(name)
	if name == toolcontract.ToolCommand {
		return true
	}
	contract, ok := toolcontract.Lookup(name)
	if !ok {
		return false
	}
	switch contract.Owner {
	case toolcontract.OwnerFilesystem, toolcontract.OwnerSourceLedger, toolcontract.OwnerSurvey:
		return true
	default:
		return false
	}
}

func hasOfferedProjectFileTool(offeredSet map[string]bool) bool {
	for name, ok := range offeredSet {
		if ok && IsProjectFileTool(name) {
			return true
		}
	}
	return false
}

func deriveSpawnFactFlags(
	host HostFacts,
	surfaceID string,
	catalog *extpacks.EffectiveCatalog,
) (canSpawnImplementer, canSpawnWebResearch, canSpawnWorkers bool, err error) {
	if len(host.SpawnAllowlist) == 0 {
		return false, false, false, nil
	}
	if catalog == nil {
		if catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return false, false, false, fmt.Errorf("spawn facts catalog: %w", err)
		}
	}
	defs, err := agentdef.LoadEffectiveWithCatalog(catalog)
	if err != nil {
		return false, false, false, fmt.Errorf("load effective agents for spawn facts: %w", err)
	}
	byID := make(map[string]agentdef.Profile, len(defs))
	for _, d := range defs {
		byID[d.ID] = d
	}
	lane, laneGated := spawn.LaneForSurface(surfaceID)
	seen := make(map[string]bool, len(host.SpawnAllowlist))
	kept := 0
	for _, raw := range host.SpawnAllowlist {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		prof, exists := byID[name]
		if !exists {
			continue
		}
		isExternal := slices.Contains(prof.Capabilities, agentdef.CapabilityExternal)
		isWorker := slices.Contains(prof.TopologyRoles, agentdef.TopologyRoleWorker)
		servesLane := !laneGated || len(prof.DispatchLanes) == 0 || slices.Contains(prof.DispatchLanes, strings.TrimSpace(lane))
		if !isWorker || !servesLane {
			continue
		}
		if !host.WebSearch && isExternal {
			continue
		}
		caps, err := cachedAgentSurfaceChecksWithCatalog(catalog, name)
		if err != nil {
			return false, false, false, fmt.Errorf("agent surface checks for %q: %w", name, err)
		}
		if !caps.ok {
			return false, false, false, fmt.Errorf("agent surface checks for %q: unresolved tool profile %q", name, prof.ToolProfile)
		}
		if host.SessionMode == string(api.SessionModeAsk) && caps.mutationCapable {
			continue
		}
		if host.RootCount == 0 && (caps.mutationCapable || caps.surveysProjectTree) {
			continue
		}
		kept++
		if caps.mutationCapable {
			canSpawnImplementer = true
		}
		if isExternal {
			canSpawnWebResearch = true
		}
	}
	return canSpawnImplementer, canSpawnWebResearch, canSpawnImplementer || canSpawnWebResearch || kept > 0, nil
}

func buildReaderFacts(
	host HostFacts,
	turn TurnProjection,
	profile sandbox.ToolProfile,
	mode string,
	offered, requestable []string,
	commandOnFloor bool,
	effects toolcontract.CommandEffects,
) (map[string]any, map[string]map[string]any, *ReaderBindingSet, error) {
	loadNativeToolFamilies()
	profileID, surfaceID := turn.ProfileID, turn.SurfaceID
	isCoordinator := surfaceID != "" || profileID == CoordinatorProfileID
	role := ReaderRoleWorker
	if isCoordinator {
		role = ReaderRoleCoordinator
	}

	catalog := host.Catalog
	if catalog == nil {
		var err error
		if catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return nil, nil, nil, fmt.Errorf("reader catalog: %w", err)
		}
	}
	readerBindings, err := HostReaderBindings(catalog)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reader bindings: %w", err)
	}
	pub, err := readerBindings.NewPublisher(role)
	if err != nil {
		return nil, nil, nil, err
	}

	offeredSet := toolNameSet(offered)
	pub.allowOfferedTools(offeredSet)
	command := commandEffectFlags(offeredSet["command"], effects)
	reachHeld := readerProfileHeldSet(profile, offeredSet, effects, host.CommandExternalHidden)
	rawCanRequest := requestableToolSet(offered, requestable)
	schemas, effectiveSchemas := resolveReaderToolSchemas(host, turn, profile, offered, catalog, command.externalExec)

	sessionPub, err := pub.ForSource(readerSourceSessionDerive)
	if err != nil {
		return nil, nil, nil, err
	}
	hasAnyGit := host.HasGit || host.HasAnyGitRoot
	if err := publishSessionScalars(sessionPub, host, hasAnyGit); err != nil {
		return nil, nil, nil, err
	}
	visionPub, err := pub.ForSource(readerSourceVision)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := PublishReaderScalar(visionPub, ReaderFactCapsVision, false); err != nil {
		return nil, nil, nil, err
	}

	buildPub, err := pub.ForSource(readerSourceBuildFacts)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := publishTurnReaderScalars(buildPub, host, turn, profile, mode, isCoordinator, offered, requestable, offeredSet, rawCanRequest, commandOnFloor, effects, command, reachHeld, effectiveSchemas, catalog); err != nil {
		return nil, nil, nil, err
	}

	if err := publishRoleReaderScalars(pub, isCoordinator, host.Profiles, profile, surfaceID, offered, requestable, offeredSet, command, schemas, effectiveSchemas, turn.ProjectedSchemas != nil, catalog); err != nil {
		return nil, nil, nil, err
	}
	if err := publishAllReaderFamilies(pub, readerBindings.Vocabulary(), host.WebSearch, offeredSet, rawCanRequest, reachHeld); err != nil {
		return nil, nil, nil, err
	}
	return pub.Project(), effectiveSchemas, readerBindings, nil
}

func resolveReaderToolSchemas(
	host HostFacts,
	turn TurnProjection,
	profile sandbox.ToolProfile,
	offered []string,
	catalog *extpacks.EffectiveCatalog,
	externalExec bool,
) (*toolschema.Config, map[string]map[string]any) {
	schemas := host.Schemas
	if (schemas == nil || len(schemas.Tools) == 0) && catalog != nil {
		if loadedSchemas, err := loadToolSchemaCached(catalog); err == nil && loadedSchemas != nil {
			schemas = loadedSchemas
		}
	}
	effectiveSchemas := resolveProjectedToolSchemas(turn.ProjectedSchemas, profile, offered, schemas, externalExec, host.SessionMode == string(api.SessionModeAsk))
	return schemas, effectiveSchemas
}

func publishTurnReaderScalars(
	buildPub *ReaderSourcePublisher,
	host HostFacts,
	turn TurnProjection,
	profile sandbox.ToolProfile,
	mode string,
	isCoordinator bool,
	offered, requestable []string,
	offeredSet, rawCanRequest map[string]bool,
	commandOnFloor bool,
	effects toolcontract.CommandEffects,
	command commandFlags,
	reachHeld map[string]bool,
	effectiveSchemas map[string]map[string]any,
	catalog *extpacks.EffectiveCatalog,
) error {
	loadableCommand := commandEffectFlags(rawCanRequest["command"], effects)
	loadableToolSet := toolNameSet(append(slices.Clone(offered), requestable...))
	loadableHeld := readerProfileHeldSet(profile, loadableToolSet, effects, host.CommandExternalHidden)
	hasAnyGit := host.HasGit || host.HasAnyGitRoot
	canSpawnImpl, canSpawnWeb, canSpawnWorkers, err := deriveSpawnFactFlags(host, turn.SurfaceID, catalog)
	if err != nil {
		return err
	}
	canGitRead, canAnyGitRead, canGitCommit, canGitBisect := deriveOfferedGitFacts(host, hasAnyGit, reachHeld)
	canRequestGitRead, canRequestGitCommit, canRequestGitBisect := deriveLoadableGitFacts(
		host, rawCanRequest["command"], canGitRead, canGitCommit, canGitBisect, loadableHeld,
	)
	runnerSecretVariableTools, canNameSecretVariable, secretProcessEnvAdmitted := secretVariableReaderFacts(
		offered, offeredSet, effectiveSchemas, command.externalExec,
	)

	if err := firstErr(
		PublishReaderScalar(buildPub, ReaderFactToolProfile, turn.ProfileID),
		PublishReaderScalar(buildPub, ReaderFactSurfaceID, turn.SurfaceID),
		PublishReaderScalar(buildPub, ReaderFactNativeEditLimitMiB, readcaps.MaxMutationBytes>>20),
		PublishReaderScalar(buildPub, ReaderFactRunnerInlineWaitSeconds, int(toolcontract.ProgramInlineWait/time.Second)),
		PublishReaderScalar(buildPub, ReaderFactRunnerParkSeconds, int(toolcontract.ProgramParkThreshold/time.Second)),
		PublishReaderScalar(buildPub, ReaderFactHasWorkspaceRoots, host.RootCount > 0),
		PublishReaderScalar(buildPub, ReaderFactMultiRoot, host.RootCount > 1),
		PublishReaderScalar(buildPub, ReaderFactCommandExternalShown, !host.CommandExternalHidden),
		PublishReaderScalar(buildPub, ReaderFactIsCoordinator, isCoordinator),
		PublishReaderScalar(buildPub, ReaderFactExecutionMode, mode),
		PublishReaderScalar(buildPub, ReaderFactCommandOnFloor, commandOnFloor),
		PublishReaderScalar(buildPub, ReaderFactHasFileTools, host.RootCount > 0 && hasOfferedProjectFileTool(offeredSet)),
		PublishReaderScalar(buildPub, ReaderFactMoreToolsLoadable, len(requestable) > 0),
		PublishReaderScalar(buildPub, ReaderFactRecallMayWiden, isCoordinator),
		PublishReaderScalar(buildPub, ReaderFactCanOrient, offeredSet["pack_board"] || offeredSet["list_dir"]),
		PublishReaderScalar(buildPub, ReaderFactCanAskUserSecret, offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"])),
		PublishReaderScalar(buildPub, ReaderFactCanNameSecretVariable, canNameSecretVariable),
		PublishReaderScalar(buildPub, ReaderFactCanCommandExternalSelector, reachHeld[toolcontract.ReachCommandExternalExecSelector]),
		PublishReaderScalar(buildPub, ReaderFactCanCommandVerify, offeredSet["command"] && command.externalExec),
		PublishReaderScalar(buildPub, ReaderFactCanRequestCommandVerify, loadableCommand.externalExec),
		PublishReaderScalar(buildPub, ReaderFactCanGitRead, canGitRead),
		PublishReaderScalar(buildPub, ReaderFactCanAnyGitRead, canAnyGitRead),
		PublishReaderScalar(buildPub, ReaderFactCanGitCommit, canGitCommit),
		PublishReaderScalar(buildPub, ReaderFactCanGitBisect, canGitBisect),
		PublishReaderScalar(buildPub, ReaderFactCanRequestGitRead, canRequestGitRead),
		PublishReaderScalar(buildPub, ReaderFactCanRequestGitCommit, canRequestGitCommit),
		PublishReaderScalar(buildPub, ReaderFactCanRequestGitBisect, canRequestGitBisect),
		PublishReaderScalar(buildPub, ReaderFactCanSpawnImplementer, canSpawnImpl),
		PublishReaderScalar(buildPub, ReaderFactCanSpawnWebResearch, canSpawnWeb),
		PublishReaderScalar(buildPub, ReaderFactCanSpawnWorkers, canSpawnWorkers),
	); err != nil {
		return err
	}

	return publishProfileAndRunnerScalars(buildPub, host, turn.ProjectedSchemas != nil, offered, requestable, offeredSet, effects, command, reachHeld, effectiveSchemas, runnerSecretVariableTools, secretProcessEnvAdmitted)
}

func publishProfileAndRunnerScalars(
	buildPub *ReaderSourcePublisher,
	host HostFacts,
	explicitProjected bool,
	offered, requestable []string,
	offeredSet map[string]bool,
	effects toolcontract.CommandEffects,
	command commandFlags,
	reachHeld map[string]bool,
	effectiveSchemas map[string]map[string]any,
	runnerSecretVariableTools []string,
	secretProcessEnvAdmitted bool,
) error {
	writeTools := orderedEnabledTools(nativeWriteTools, offeredSet)
	runnerMutates := commandEffectFlags(true, effects).mutation
	if offeredSet[toolcontract.ToolPython] && runnerMutates {
		writeTools = append([]string{toolcontract.ToolPython}, writeTools...)
	}
	if command.mutation {
		writeTools = append([]string{toolcontract.ToolCommand}, writeTools...)
	}
	surveyTools := orderedEnabledTools(surveyToolDisplayOrder, offeredSet)
	allReachable := toolNameSet(append(slices.Clone(offered), requestable...))
	mutationCapable := toolSetMutationCapable(allReachable, runnerMutates)
	connects := command.mutation && command.externalExec
	localListenTools := runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLocalListen, "capability_request.local_listen", connects)
	loopbackConnectTools := runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLoopbackConnect, "capability_request.loopback_connect", connects)
	producesVisual := command.externalExec || anyOfferedInClass(offeredSet, toolcontract.ClassProducesVisual)

	return firstErr(
		PublishReaderScalar(buildPub, ReaderFactProfileCommandMutation, command.mutation),
		PublishReaderScalar(buildPub, ReaderFactProfileCommandExternalExec, command.externalExec),
		PublishReaderScalar(buildPub, ReaderFactProfileCommandNetworkEgress, command.networkEgress),
		PublishReaderScalar(buildPub, ReaderFactProfileHasCodeRewrite, command.mutation && (offeredSet["code_rewrite"] || toolcontract.CommandLanguageReachable("code-rewrite", reachHeld))),
		PublishReaderScalar(buildPub, ReaderFactPythonResolvesSecrets, host.PythonSession.RequestAuthority(offeredSet["python"], host.PythonServices, effects).ResolvesSecrets),
		PublishReaderScalar(buildPub, ReaderFactProfileHasManagedSecrets, len(nativeSecretTools) > 0 && allPresent(nativeSecretTools, offeredSet)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasPageControls, hasToolFamily(offeredSet, "page")),
		PublishReaderScalar(buildPub, ReaderFactProfileHasRetrieval, profileHasRetrievalTool(offeredSet)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasScanDrilldown, profileHasScanDrilldownTools(offeredSet)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasSummarize, offeredSet["summarize"] || toolcontract.CommandLanguageReachable("summarize", reachHeld)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasSurveyRepo, offeredSet["survey_repo"] || toolcontract.CommandLanguageReachable("repo-map", reachHeld)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasTerminalCapture, command.externalExec),
		PublishReaderScalar(buildPub, ReaderFactProfileProducesVisual, producesVisual),
		PublishReaderScalar(buildPub, ReaderFactProgramLocalListen, anyToolInClass(localListenTools, toolcontract.ClassProgramExecution)),
		PublishReaderScalar(buildPub, ReaderFactProgramLoopbackConnect, anyToolInClass(loopbackConnectTools, toolcontract.ClassProgramExecution)),
		PublishReaderScalar(buildPub, ReaderFactProfileCanParkCommand, toolschema.SchemaAcceptsField(effectiveSchemas["command"], "until_complete")),
		PublishReaderScalar(buildPub, ReaderFactProfileHasWriteTools, len(writeTools) > 0 || command.mutation),
		PublishReaderScalar(buildPub, ReaderFactProfileMutationCapable, mutationCapable),
		PublishReaderScalar(buildPub, ReaderFactProgressGatedTools, progressGatedOfferedTools(offeredSet, command.mutation)),
		PublishReaderScalar(buildPub, ReaderFactProgressUngatedLifecycleTools, progress.UngatedLifecycleTools(offeredSet)),
		PublishReaderScalar(buildPub, ReaderFactRunnerCapabilityRequestTools, projectedSchemaTools(offered, effectiveSchemas, "capability_request", true)),
		PublishReaderScalar(buildPub, ReaderFactRunnerDirectIPTools, runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityDirectIP, "capability_request.direct_ip", connects)),
		PublishReaderScalar(buildPub, ReaderFactRunnerHostResourcesTools, projectedSchemaTools(offered, effectiveSchemas, "capability_request.host_resources", false)),
		PublishReaderScalar(buildPub, ReaderFactRunnerLocalListenTools, localListenTools),
		PublishReaderScalar(buildPub, ReaderFactRunnerLoopbackConnectTools, loopbackConnectTools),
		PublishReaderScalar(buildPub, ReaderFactRunnerSecretUseTools, projectedSchemaTools(offered, effectiveSchemas, "secret_use", false)),
		PublishReaderScalar(buildPub, ReaderFactRunnerSecretVariableTools, runnerSecretVariableTools),
		PublishReaderScalar(buildPub, ReaderFactSecretProcessEnvAdmitted, secretProcessEnvAdmitted),
		PublishReaderScalar(buildPub, ReaderFactRunnerSocketTools, runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilitySocket, "capability_request.socket_paths", connects)),
		PublishReaderScalar(buildPub, ReaderFactRunnerSocksProxyTools, projectedSchemaTools(offered, effectiveSchemas, "socks_proxy", false)),
		PublishReaderScalar(buildPub, ReaderFactRunnerWriteRootTools, runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityWriteRoot, "capability_request.write_root", command.mutation && command.externalExec)),
		PublishReaderScalar(buildPub, ReaderFactToolCheckScanDrilldownTools, scanDrilldownToolsForCheck(offeredSet)),
		PublishReaderScalar(buildPub, ReaderFactToolCheckSurveyTools, surveyTools),
		PublishReaderScalar(buildPub, ReaderFactToolCheckVerifyTools, verifyToolsForCheck(offeredSet, command.externalExec)),
		PublishReaderScalar(buildPub, ReaderFactToolCheckWriteTools, writeTools),
	)
}

func anyOfferedInClass(offered map[string]bool, class toolcontract.Class) bool {
	for _, name := range toolcontract.ClassMembers(class) {
		if offered[name] {
			return true
		}
	}
	return false
}

func anyToolInClass(tools []string, class toolcontract.Class) bool {
	for _, name := range tools {
		if toolcontract.IsClass(name, class) {
			return true
		}
	}
	return false
}

func publishRoleReaderScalars(
	pub *ReaderPublisher,
	isCoordinator bool,
	profiles []sandbox.ToolProfile,
	profile sandbox.ToolProfile,
	surfaceID string,
	offered, requestable []string,
	offeredSet map[string]bool,
	command commandFlags,
	schemas *toolschema.Config,
	effectiveSchemas map[string]map[string]any,
	explicitProjected bool,
	catalog *extpacks.EffectiveCatalog,
) error {
	runOffered := offered
	if !command.externalExec {
		runOffered = filterToolName(offered, "command")
	}
	visPub, err := pub.ForSource(readerSourceVisualShow)
	if err != nil {
		return err
	}
	if err := publishVisualShowFacts(visPub, runOffered, requestable); err != nil {
		return err
	}
	if isCoordinator {
		coordPub, err := pub.ForSource(readerSourceCoordinatorFacts)
		if err != nil {
			return err
		}
		return publishCoordinatorReaderFacts(coordPub, profiles, surfaceID, offered, requestable, offeredSet, command.mutation, schemas)
	}
	workerPub, err := pub.ForSource(readerSourceWorkerFacts)
	if err != nil {
		return err
	}
	toolViews := buildAgentToolArgViews(offered, effectiveSchemas, explicitProjected, schemas)
	return publishWorkerReaderFacts(workerPub, profile, offered, requestable, toolViews, schemas, catalog)
}

func buildAgentToolArgViews(
	offered []string,
	effectiveSchemas map[string]map[string]any,
	explicitProjected bool,
	schemas *toolschema.Config,
) []AgentToolArgView {
	toolViews := make([]AgentToolArgView, 0, len(offered))
	for _, name := range offered {
		view := AgentToolArgView{Name: name}
		if proj, ok := effectiveSchemas[name]; ok {
			view.RequiredArgs, _ = toolschema.ArgFieldSummary(proj)
		} else if !explicitProjected && schemas != nil {
			if meta, ok := schemas.ToolMeta(name); ok {
				view.RequiredArgs, _ = toolschema.ArgFieldSummary(meta.ArgsSchema)
			}
		}
		toolViews = append(toolViews, view)
	}
	return toolViews
}

func secretVariableReaderFacts(
	offered []string,
	offeredSet map[string]bool,
	effectiveSchemas map[string]map[string]any,
	externalExec bool,
) ([]string, bool, bool) {
	runnerSecretVariableTools := make([]string, 0, 2)
	for _, tool := range offered {
		if contract, ok := toolcontract.Lookup(tool); ok && contract.SecretReferenceSurface == toolcontract.SecretSurfaceCommand {
			runnerSecretVariableTools = append(runnerSecretVariableTools, tool)
		}
	}
	canNameSecretVariable := (offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"]) && toolschema.SchemaAcceptsField(effectiveSchemas["ask_user"], "secret.variable")) ||
		(offeredSet["secret_generate"] && toolschema.SchemaAcceptsField(effectiveSchemas["secret_generate"], "variable"))
	secretProcessEnvAdmitted := len(runnerSecretVariableTools) > 0 && externalExec
	return runnerSecretVariableTools, canNameSecretVariable, secretProcessEnvAdmitted
}

func publishCoordinatorReaderFacts(
	coordPub *ReaderSourcePublisher,
	profiles []sandbox.ToolProfile,
	surfaceID string,
	offered, requestable []string,
	offeredSet map[string]bool,
	commandMutates bool,
	schemas *toolschema.Config,
) error {
	var (
		scopeData CoordinatorPathScopeData
		err       error
	)
	if surfaceID == "implement_investigate" {
		scopeData, err = LoadInvestigatePathScopes()
	} else {
		scopeData, err = CoordinatorPathScopesFromProfiles(profiles)
	}
	if err != nil {
		return err
	}
	var reqCaps []string
	if len(requestable) > 0 && offeredSet["request_tools"] {
		roster, err := RequestableTools(requestable, schemas)
		if err != nil {
			return err
		}
		reqCaps = RequestableCapabilities(roster)
	}
	var cv SurfaceCardVars
	if surfaceID != "" {
		card, err := LoadCoordinatorSurfaceCard(surfaceID)
		if err != nil {
			return err
		}
		cv = CoordinatorSurfaceCardVars(card, offered, requestable, commandMutates)
	}
	return firstErr(
		PublishReaderScalar(coordPub, ReaderFactReadGlobs, scopeData.ReadGlobs),
		PublishReaderScalar(coordPub, ReaderFactWriteGlobs, scopeData.WriteGlobs),
		PublishReaderScalar(coordPub, ReaderFactLaneSSyncTools, LaneSyncTools(offered)),
		PublishReaderScalar(coordPub, ReaderFactVisualReviewCadence, "on_request"),
		PublishReaderScalar(coordPub, ReaderFactRequestableCapabilities, reqCaps),
		PublishReaderScalar(coordPub, ReaderFactSurfaceCardLabel, cv.Label),
		PublishReaderScalar(coordPub, ReaderFactSurfaceCardRule, cv.Rule),
		PublishReaderScalar(coordPub, ReaderFactSurfacePublishesText, cv.PublishesText),
		PublishReaderScalar(coordPub, ReaderFactCardMayEdit, cv.MayEdit),
		PublishReaderScalar(coordPub, ReaderFactCardMayRun, cv.MayRun),
		PublishReaderScalar(coordPub, ReaderFactCardMayDispatch, cv.MayDispatch),
		PublishReaderScalar(coordPub, ReaderFactCardEditDeferred, cv.EditDeferred),
		PublishReaderScalar(coordPub, ReaderFactCardOnlyTools, cv.OnlyTools),
		PublishReaderScalar(coordPub, ReaderFactAgentTools, []map[string]any(nil)),
		PublishReaderScalar(coordPub, ReaderFactWorkerCheckIns, []map[string]any(nil)),
		PublishReaderScalar(coordPub, ReaderFactRejectCodes, []map[string]any(nil)),
	)
}

func publishWorkerReaderFacts(
	workerPub *ReaderSourcePublisher,
	profile sandbox.ToolProfile,
	offered, requestable []string,
	toolViews []AgentToolArgView,
	schemas *toolschema.Config,
	catalog *extpacks.EffectiveCatalog,
) error {
	toolsCtx := make([]map[string]any, len(toolViews))
	for i, t := range toolViews {
		toolsCtx[i] = map[string]any{
			"name":          t.Name,
			"required_args": t.RequiredArgs,
		}
	}
	var reqCaps []string
	if len(requestable) > 0 {
		roster, err := RequestableTools(requestable, schemas)
		if err != nil {
			return err
		}
		reqCaps = RequestableCapabilities(roster)
	}
	var codesCtx []map[string]any
	if catalog != nil {
		if policy, err := loadHintPolicyCached(catalog); err == nil {
			if hints, err := loadHintCodeRowsCached(catalog.Revision, policy); err == nil {
				rejectCodes := recoverableRejectCodes(hints, append(slices.Clone(offered), requestable...))
				codesCtx = make([]map[string]any, len(rejectCodes))
				for i, c := range rejectCodes {
					codesCtx[i] = map[string]any{
						"code":               c.Code,
						"branch_instruction": c.BranchInstruction,
					}
				}
			}
		}
	}
	return firstErr(
		PublishReaderScalar(workerPub, ReaderFactReadGlobs, []string(nil)),
		PublishReaderScalar(workerPub, ReaderFactWriteGlobs, slices.Clone(profile.WriteGlobs)),
		PublishReaderScalar(workerPub, ReaderFactLaneSSyncTools, []string(nil)),
		PublishReaderScalar(workerPub, ReaderFactVisualReviewCadence, ""),
		PublishReaderScalar(workerPub, ReaderFactRequestableCapabilities, reqCaps),
		PublishReaderScalar(workerPub, ReaderFactSurfaceCardLabel, ""),
		PublishReaderScalar(workerPub, ReaderFactSurfaceCardRule, ""),
		PublishReaderScalar(workerPub, ReaderFactSurfacePublishesText, false),
		PublishReaderScalar(workerPub, ReaderFactCardMayEdit, false),
		PublishReaderScalar(workerPub, ReaderFactCardMayRun, false),
		PublishReaderScalar(workerPub, ReaderFactCardMayDispatch, false),
		PublishReaderScalar(workerPub, ReaderFactCardEditDeferred, false),
		PublishReaderScalar(workerPub, ReaderFactCardOnlyTools, []string(nil)),
		PublishReaderScalar(workerPub, ReaderFactAgentTools, toolsCtx),
		PublishReaderScalar(workerPub, ReaderFactWorkerCheckIns, CheckInVars(CheckIns(slices.Concat(offered, requestable)))),
		PublishReaderScalar(workerPub, ReaderFactRejectCodes, codesCtx),
	)
}

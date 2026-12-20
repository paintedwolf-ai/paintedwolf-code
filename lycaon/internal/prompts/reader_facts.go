package prompts

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/toolschema"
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
		if mapped, mapErr := ToolProfileForAgent(scopeID); mapErr == nil && hasProfileID(profiles, mapped) {
			profileID = mapped
		} else if agents, loadErr := agentdef.LoadEffectiveWithCatalog(catalog); loadErr == nil {
			for _, a := range agents {
				if a.ID == scopeID {
					profileID = strings.TrimSpace(a.ToolProfile)
					break
				}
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
	if name == "command" {
		return true
	}
	contract, ok := toolcontract.Lookup(name)
	if !ok {
		return false
	}
	switch contract.Owner {
	case "filesystem", "source_ledger", "survey":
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
) (canSpawnImplementer, canSpawnWebResearch, canSpawnWorkers bool) {
	if len(host.SpawnAllowlist) == 0 {
		return false, false, false
	}
	var byID map[string]agentdef.Profile
	if catalog != nil {
		if defs, err := agentdef.LoadEffectiveWithCatalog(catalog); err == nil {
			byID = make(map[string]agentdef.Profile, len(defs))
			for _, d := range defs {
				byID[d.ID] = d
			}
		}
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
		if byID != nil {
			if _, exists := byID[name]; !exists {
				continue
			}
		}
		var isExternal, isWorker, servesLane bool
		if prof, ok := byID[name]; ok {
			isExternal = slices.Contains(prof.Capabilities, agentdef.CapabilityExternal)
			isWorker = slices.Contains(prof.TopologyRoles, agentdef.TopologyRoleWorker)
			servesLane = !laneGated || len(prof.DispatchLanes) == 0 || slices.Contains(prof.DispatchLanes, strings.TrimSpace(lane))
		} else {
			isExternal = agentdef.DeclaresAny(name, agentdef.CapabilityExternal)
			isWorker = agentdef.IsWorker(name)
			servesLane = !laneGated || agentdef.ServesLane(name, lane)
		}
		if !isWorker || !servesLane {
			continue
		}
		if !host.WebSearch && isExternal {
			continue
		}
		caps := cachedAgentSurfaceChecks(name)
		if host.SessionMode == "ask" && caps.ok && caps.mutationCapable {
			continue
		}
		if host.RootCount == 0 && caps.ok && (caps.mutationCapable || caps.surveysProjectTree) {
			continue
		}
		kept++
		if caps.ok && caps.mutationCapable {
			canSpawnImplementer = true
		}
		if isExternal {
			canSpawnWebResearch = true
		}
	}
	return canSpawnImplementer, canSpawnWebResearch, canSpawnImplementer || canSpawnWebResearch || kept > 0
}

func buildReaderFacts(
	host HostFacts,
	turn TurnProjection,
	profile sandbox.ToolProfile,
	mode string,
	offered, requestable []string,
	commandOnFloor bool,
	effects toolcontract.CommandEffects,
) (map[string]any, map[string][]string, map[string]map[string]any, error) {
	loadNativeToolFamilies()
	profileID, surfaceID := turn.ProfileID, turn.SurfaceID
	isCoordinator := surfaceID != "" || profileID == CoordinatorProfileID
	offeredSet := toolNameSet(offered)
	command := commandEffectFlags(offeredSet["command"], effects)
	reachHeld := readerProfileHeldSet(profile, offeredSet, effects, host.CommandExternalHidden)
	sessionMode := host.SessionMode

	writeTools := orderedEnabledTools(nativeWriteTools, offeredSet)
	runnerMutates := commandEffectFlags(true, effects).mutation
	if offeredSet["python"] && runnerMutates {
		writeTools = append([]string{"python"}, writeTools...)
	}
	if command.mutation {
		writeTools = append([]string{"command"}, writeTools...)
	}
	surveyTools := orderedEnabledTools(surveyToolDisplayOrder, offeredSet)

	rawCanRequest := requestableToolSet(offered, requestable)
	loadableCommand := commandEffectFlags(rawCanRequest["command"], effects)
	loadableToolSet := toolNameSet(append(slices.Clone(offered), requestable...))
	loadableHeld := readerProfileHeldSet(profile, loadableToolSet, effects, host.CommandExternalHidden)

	allReachable := toolNameSet(append(slices.Clone(offered), requestable...))
	mutationCapable := toolSetMutationCapable(allReachable, runnerMutates)

	catalog, _ := extpacks.CatalogForConsumers()
	schemas := host.Schemas
	if (schemas == nil || len(schemas.Tools) == 0) && catalog != nil {
		if loadedSchemas, err := loadToolSchemaCached(catalog); err == nil && loadedSchemas != nil {
			schemas = loadedSchemas
		}
	}
	effectiveSchemas := resolveProjectedToolSchemas(turn.ProjectedSchemas, profile, offered, schemas, command.externalExec, sessionMode == "ask")
	explicitProjected := turn.ProjectedSchemas != nil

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

	connects := command.mutation && command.externalExec
	canSpawnImpl, canSpawnWeb, canSpawnWorkers := deriveSpawnFactFlags(host, surfaceID, catalog)
	hasAnyGit := host.HasGit || host.HasAnyGitRoot
	canGitRead, canAnyGitRead, canGitCommit, canGitBisect := deriveOfferedGitFacts(host, hasAnyGit, reachHeld)
	canRequestGitRead, canRequestGitCommit, canRequestGitBisect := deriveLoadableGitFacts(
		host, rawCanRequest["command"], canGitRead, canGitCommit, canGitBisect, loadableHeld,
	)

	runnerSecretVariableTools, canNameSecretVariable, secretProcessEnvAdmitted := secretVariableReaderFacts(
		offered, offeredSet, effectiveSchemas, command.externalExec,
	)

	f := ReaderFacts{
		CanAnyGitRead:                 canAnyGitRead,
		CanAskUserSecret:              offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"]),
		CanNameSecretVariable:         canNameSecretVariable,
		CanCommandExternalSelector:    reachHeld[toolcontract.ReachCommandExternalExecSelector],
		CanCommandVerify:              offeredSet["command"] && command.externalExec,
		CanGitBisect:                  canGitBisect,
		CanGitCommit:                  canGitCommit,
		CanGitRead:                    canGitRead,
		CanOrient:                     offeredSet["pack_board"] || offeredSet["list_dir"],
		CanRequestCommandVerify:       loadableCommand.externalExec,
		CanRequestGitBisect:           canRequestGitBisect,
		CanRequestGitCommit:           canRequestGitCommit,
		CanRequestGitRead:             canRequestGitRead,
		CanSpawnImplementer:           canSpawnImpl,
		CanSpawnWebResearch:           canSpawnWeb,
		CanSpawnWorkers:               canSpawnWorkers,
		CapsVision:                    false,
		CommandExternalHidden:         host.CommandExternalHidden,
		CommandExternalShown:          !host.CommandExternalHidden,
		CommandOnFloor:                commandOnFloor,
		ExecutionMode:                 mode,
		HasAnyGitRoot:                 hasAnyGit,
		HasFileTools:                  host.RootCount > 0 && hasOfferedProjectFileTool(offeredSet),
		HasGit:                        host.HasGit,
		HasWorkspaceRoots:             host.RootCount > 0,
		IsCoordinator:                 isCoordinator,
		MoreToolsLoadable:             false,
		MultiRoot:                     host.RootCount > 1,
		NativeEditLimitMiB:            readcaps.MaxMutationBytes >> 20,
		OnWorkerBranch:                host.OnWorkerBranch,
		ProfileCommandMutation:        command.mutation,
		ProfileCommandExternalExec:    command.externalExec,
		ProfileCommandNetworkEgress:   command.networkEgress,
		ProfileHasCodeRewrite:         command.mutation && (offeredSet["code_rewrite"] || toolcontract.CommandLanguageReachable("code-rewrite", reachHeld)),
		PythonResolvesSecrets:         host.PythonSession.RequestAuthority(offeredSet["python"], host.PythonServices, effects).ResolvesSecrets,
		ProfileHasManagedSecrets:      len(nativeSecretTools) > 0 && allPresent(nativeSecretTools, offeredSet),
		ProfileHasPageControls:        hasToolFamily(offeredSet, "page"),
		ProfileHasRetrieval:           profileHasRetrievalTool(offeredSet),
		ProfileHasScanDrilldown:       profileHasScanDrilldownTools(offeredSet),
		ProfileHasSummarize:           offeredSet["summarize"] || toolcontract.CommandLanguageReachable("summarize", reachHeld),
		ProfileHasSurveyRepo:          offeredSet["survey_repo"] || toolcontract.CommandLanguageReachable("repo-map", reachHeld),
		ProfileHasTerminalCapture:     command.externalExec,
		ProfileCanParkCommand:         toolschema.SchemaAcceptsField(effectiveSchemas["command"], "until_complete"),
		ProfileHasWriteTools:          len(writeTools) > 0 || command.mutation,
		ProfileMutationCapable:        mutationCapable,
		ProgressGatedTools:            progressGatedOfferedTools(offeredSet, command.mutation),
		ProgressUngatedLifecycleTools: progress.UngatedLifecycleTools(offeredSet),
		RecallMayWiden:                isCoordinator,
		ReviewsConfinedWrites:         host.ReviewsConfinedWrites,
		RootCount:                     host.RootCount,
		RunnerCapabilityRequestTools:  projectedSchemaTools(offered, effectiveSchemas, "capability_request", true),
		RunnerInlineWaitSeconds:       int(toolcontract.ProgramInlineWait / time.Second),
		RunnerParkSeconds:             int(toolcontract.ProgramParkThreshold / time.Second),
		RunnerDirectIPTools:           runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityDirectIP, "capability_request.direct_ip", connects),
		RunnerHostResourcesTools:      projectedSchemaTools(offered, effectiveSchemas, "capability_request.host_resources", false),
		RunnerLocalListenTools:        runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLocalListen, "capability_request.local_listen", connects),
		RunnerLoopbackConnectTools:    runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLoopbackConnect, "capability_request.loopback_connect", connects),
		RunnerSecretUseTools:          projectedSchemaTools(offered, effectiveSchemas, "secret_use", false),
		RunnerSecretVariableTools:     runnerSecretVariableTools,
		SecretProcessEnvAdmitted:      secretProcessEnvAdmitted,
		RunnerSocketTools:             runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilitySocket, "capability_request.socket_paths", connects),
		RunnerSocksProxyTools:         projectedSchemaTools(offered, effectiveSchemas, "socks_proxy", false),
		RunnerWriteRootTools:          runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityWriteRoot, "capability_request.write_root", command.mutation && command.externalExec),
		SessionMode:                   sessionMode,
		SessionScratchDir:             strings.TrimSpace(host.SessionScratchDir),
		SurfaceID:                     surfaceID,
		ToolCheckScanDrilldownTools:   scanDrilldownToolsForCheck(offeredSet),
		ToolCheckSurveyTools:          surveyTools,
		ToolCheckVerifyTools:          verifyToolsForCheck(offeredSet, command.externalExec),
		ToolCheckWriteTools:           writeTools,
		ToolProfile:                   profileID,
		WebSearchEnabled:              host.WebSearch,
	}

	if isCoordinator {
		if err := fillCoordinatorReaderFacts(host.Profiles, surfaceID, offered, requestable, offeredSet, command.mutation, command.externalExec, schemas, &f); err != nil {
			return nil, nil, nil, err
		}
	} else {
		if err := fillWorkerReaderFacts(profile, offered, requestable, command.externalExec, toolViews, schemas, catalog, &f); err != nil {
			return nil, nil, nil, err
		}
	}

	if err := populateReaderFamilyMaps(host.WebSearch, offeredSet, rawCanRequest, reachHeld, catalog, &f); err != nil {
		return nil, nil, nil, err
	}
	factTools := buildFactToolDependencies(offeredSet, f)
	return f.Map(), factTools, effectiveSchemas, nil
}

func buildFactToolDependencies(offeredSet map[string]bool, f ReaderFacts) map[string][]string {
	deps := make(map[string][]string)
	add := func(factKey string, tools ...string) {
		var kept []string
		for _, tool := range tools {
			tool = strings.TrimSpace(tool)
			if tool == "" || !offeredSet[tool] || slices.Contains(kept, tool) {
				continue
			}
			kept = append(kept, tool)
		}
		if len(kept) == 0 {
			return
		}
		slices.Sort(kept)
		deps[factKey] = kept
	}
	for name, ok := range f.ProfileHas {
		if ok {
			add("profile_has_"+name, name)
		}
	}
	add("progress_gated_tools", f.ProgressGatedTools...)
	add("progress_ungated_lifecycle_tools", f.ProgressUngatedLifecycleTools...)
	add("runner_capability_request_tools", f.RunnerCapabilityRequestTools...)
	add("runner_direct_ip_tools", f.RunnerDirectIPTools...)
	add("runner_host_resources_tools", f.RunnerHostResourcesTools...)
	add("runner_local_listen_tools", f.RunnerLocalListenTools...)
	add("runner_loopback_connect_tools", f.RunnerLoopbackConnectTools...)
	add("runner_secret_use_tools", f.RunnerSecretUseTools...)
	add("runner_secret_variable_tools", f.RunnerSecretVariableTools...)
	add("runner_socket_tools", f.RunnerSocketTools...)
	add("runner_socks_proxy_tools", f.RunnerSocksProxyTools...)
	add("runner_write_root_tools", f.RunnerWriteRootTools...)
	add("tool_check_scan_drilldown_tools", f.ToolCheckScanDrilldownTools...)
	add("tool_check_survey_tools", f.ToolCheckSurveyTools...)
	add("tool_check_verify_tools", f.ToolCheckVerifyTools...)
	add("tool_check_write_tools", f.ToolCheckWriteTools...)
	add("lane_sync_tools", f.LaneSSyncTools...)
	if f.CanAskUserSecret {
		add("can_ask_user_secret", "ask_user")
	}
	if f.CanCommandVerify {
		add("can_command_verify", "command")
	}
	if f.CanNameSecretVariable {
		add("can_name_secret_variable", "ask_user", "secret_generate")
	}
	if f.CanOrient {
		add("can_orient", "pack_board", "list_dir")
	}
	if f.CommandOnFloor {
		add("command_on_floor", "command")
	}
	if f.HasFileTools {
		var fileTools []string
		for name, ok := range offeredSet {
			if ok && IsProjectFileTool(name) {
				fileTools = append(fileTools, name)
			}
		}
		add("has_file_tools", fileTools...)
	}
	if f.ProfileCommandMutation {
		add("profile_command_mutation", "command")
	}
	if f.ProfileCommandExternalExec {
		add("profile_command_external_exec", "command")
	}
	if f.ProfileCommandNetworkEgress {
		add("profile_command_network_egress", "command")
	}
	if f.ProfileHasCodeRewrite {
		add("profile_has_code_rewrite", "code_rewrite", "command")
	}
	if f.PythonResolvesSecrets {
		add("python_resolves_secrets", "python")
	}
	if f.ProfileHasManagedSecrets {
		add("profile_has_managed_secrets", nativeSecretTools...)
	}
	if f.ProfileHasPageControls {
		var pageTools []string
		for name, ok := range offeredSet {
			if ok && strings.HasPrefix(name, "page_") {
				pageTools = append(pageTools, name)
			}
		}
		add("profile_has_page_controls", pageTools...)
	}
	if f.ProfileHasSummarize {
		add("profile_has_summarize", "summarize", "command")
	}
	if f.ProfileHasSurveyRepo {
		add("profile_has_survey_repo", "survey_repo", "command")
	}
	if f.ProfileHasTerminalCapture {
		add("profile_has_terminal_capture", "command")
	}
	if f.ProfileCanParkCommand {
		add("profile_can_park_command", "command")
	}
	if f.ProfileHasWriteTools {
		add("profile_has_write_tools", append(slices.Clone(f.ToolCheckWriteTools), "command")...)
	}
	if f.SecretProcessEnvAdmitted {
		add("secret_process_env_admitted", f.RunnerSecretVariableTools...)
	}
	return deps
}

func secretVariableReaderFacts(
	offered []string,
	offeredSet map[string]bool,
	effectiveSchemas map[string]map[string]any,
	externalExec bool,
) ([]string, bool, bool) {
	runnerSecretVariableTools := make([]string, 0, 2)
	for _, tool := range offered {
		if tool == "command" || tool == "verify" {
			runnerSecretVariableTools = append(runnerSecretVariableTools, tool)
		}
	}
	canNameSecretVariable := (offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"]) && toolschema.SchemaAcceptsField(effectiveSchemas["ask_user"], "secret.variable")) ||
		(offeredSet["secret_generate"] && toolschema.SchemaAcceptsField(effectiveSchemas["secret_generate"], "variable"))
	secretProcessEnvAdmitted := len(runnerSecretVariableTools) > 0 && externalExec
	return runnerSecretVariableTools, canNameSecretVariable, secretProcessEnvAdmitted
}

func populateReaderFamilyMaps(
	webSearch bool,
	offeredSet, rawCanRequest, reachHeld map[string]bool,
	catalog *extpacks.EffectiveCatalog,
	f *ReaderFacts,
) error {
	vocab, err := BuildReaderFactVocabulary(catalog)
	if err != nil {
		return err
	}
	f.ProfileHas = make(map[string]bool, len(vocab.Tools))
	for name := range vocab.Tools {
		if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; isScalar {
			continue
		}
		f.ProfileHas[name] = offeredSet[name]
	}
	for name, ok := range offeredSet {
		if ok && toolschema.ValidToolName(name) {
			if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; !isScalar {
				f.ProfileHas[name] = true
			}
		}
	}
	if !webSearch {
		f.ProfileHas["fetch_url"] = false
		f.ProfileHas["web_search"] = false
	}

	f.ProfileCanRequest = make(map[string]bool, len(vocab.Tools))
	for name := range vocab.Tools {
		f.ProfileCanRequest[name] = rawCanRequest[name]
	}
	for name, ok := range rawCanRequest {
		if ok {
			f.ProfileCanRequest[name] = true
		}
	}

	f.Mints = evidenceMints(reachHeld)
	f.ReceiptKind = evidence.ActiveBinding().ReceiptKinds()
	for name := range vocab.ReceiptTools {
		if _, ok := f.ReceiptKind[name]; !ok {
			f.ReceiptKind[name] = ""
		}
	}

	programs := toolcontract.DeclaredCommandPrograms()
	f.CanRun = make(map[string]bool, len(programs))
	for _, name := range programs {
		f.CanRun[name] = toolcontract.CommandLanguageReachable(name, reachHeld)
	}

	f.AgentHasSkill = make(map[string]bool, len(vocab.SkillKeys))
	for _, key := range vocab.SkillKeys {
		f.AgentHasSkill[key] = false
	}
	return nil
}

func fillCoordinatorReaderFacts(
	profiles []sandbox.ToolProfile,
	surfaceID string,
	offered, requestable []string,
	offeredSet map[string]bool,
	commandMutates bool,
	commandExternalExec bool,
	schemas *toolschema.Config,
	f *ReaderFacts,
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
	f.ReadGlobs = scopeData.ReadGlobs
	f.WriteGlobs = scopeData.WriteGlobs
	f.LaneSSyncTools = LaneSyncTools(offered)
	f.VisualReviewCadence = "on_request"
	f.MoreToolsLoadable = len(requestable) > 0
	if len(requestable) > 0 && offeredSet["request_tools"] {
		roster, err := RequestableTools(requestable, schemas)
		if err != nil {
			return err
		}
		f.RequestableCapabilities = RequestableCapabilities(roster)
	}
	if surfaceID != "" {
		card, err := LoadCoordinatorSurfaceCard(surfaceID)
		if err != nil {
			return err
		}
		cv := CoordinatorSurfaceCardVars(card, offered, requestable, commandMutates)
		f.SurfaceCardLabel = cv.Label
		f.SurfaceCardRule = cv.Rule
		f.SurfacePublishesText = cv.PublishesText
		f.CardMayEdit = cv.MayEdit
		f.CardMayRun = cv.MayRun
		f.CardMayDispatch = cv.MayDispatch
		f.CardEditDeferred = cv.EditDeferred
		f.CardOnlyTools = cv.OnlyTools
	}
	runOffered := offered
	if !commandExternalExec {
		runOffered = filterToolName(offered, "command")
	}
	fillVisualShowFacts(runOffered, requestable, f)
	return nil
}

func fillWorkerReaderFacts(
	profile sandbox.ToolProfile,
	offered, requestable []string,
	commandExternalExec bool,
	toolViews []AgentToolArgView,
	schemas *toolschema.Config,
	catalog *extpacks.EffectiveCatalog,
	f *ReaderFacts,
) error {
	toolsCtx := make([]map[string]any, len(toolViews))
	for i, t := range toolViews {
		toolsCtx[i] = map[string]any{
			"name":          t.Name,
			"required_args": t.RequiredArgs,
		}
	}
	f.AgentTools = toolsCtx
	f.WorkerCheckIns = CheckInVars(CheckIns(slices.Concat(offered, requestable)))
	f.WriteGlobs = slices.Clone(profile.WriteGlobs)
	f.MoreToolsLoadable = len(requestable) > 0
	if len(requestable) > 0 {
		roster, err := RequestableTools(requestable, schemas)
		if err != nil {
			return err
		}
		f.RequestableCapabilities = RequestableCapabilities(roster)
	}
	if catalog != nil {
		if policy, err := loadHintPolicyCached(catalog); err == nil {
			if hints, err := loadHintCodeRowsCached(catalog.Revision, policy); err == nil {
				rejectCodes := recoverableRejectCodes(hints, append(slices.Clone(offered), requestable...))
				codesCtx := make([]map[string]any, len(rejectCodes))
				for i, c := range rejectCodes {
					codesCtx[i] = map[string]any{
						"code":               c.Code,
						"branch_instruction": c.BranchInstruction,
					}
				}
				f.RejectCodes = codesCtx
			}
		}
	}
	runOffered := offered
	if !commandExternalExec {
		runOffered = filterToolName(offered, "command")
	}
	fillVisualShowFacts(runOffered, requestable, f)
	return nil
}

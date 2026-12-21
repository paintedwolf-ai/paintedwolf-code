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

func offeredProjectFileTools(offeredSet map[string]bool) []string {
	var out []string
	for name, ok := range offeredSet {
		if ok && IsProjectFileTool(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

type factToolRecorder struct {
	offered map[string]bool
	deps    map[string][]string
}

func newFactToolRecorder(offered map[string]bool) *factToolRecorder {
	return &factToolRecorder{
		offered: offered,
		deps:    make(map[string][]string),
	}
}

func (r *factToolRecorder) record(factKey string, tools ...string) {
	if r == nil {
		return
	}
	kept := r.deps[factKey]
	for _, tool := range tools {
		tool = strings.TrimSpace(tool)
		if tool == "" || !r.offered[tool] || slices.Contains(kept, tool) {
			continue
		}
		kept = append(kept, tool)
	}
	if len(kept) == 0 {
		return
	}
	slices.Sort(kept)
	r.deps[factKey] = kept
}

func (r *factToolRecorder) bool(factKey string, value bool, contributors ...string) bool {
	if value {
		r.record(factKey, contributors...)
	}
	return value
}

func (r *factToolRecorder) tools(factKey string, list []string) []string {
	r.record(factKey, list...)
	return list
}

func toolOrCommandProgramContributors(offeredSet, reachHeld map[string]bool, toolName, programName string) []string {
	var contributors []string
	if offeredSet[toolName] {
		contributors = append(contributors, toolName)
	}
	if toolcontract.CommandLanguageReachable(programName, reachHeld) {
		contributors = append(contributors, "command")
	}
	return contributors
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

func resolveReaderSchemasAndToolViews(
	host HostFacts,
	turn TurnProjection,
	profile sandbox.ToolProfile,
	offered []string,
	externalExec bool,
	sessionMode string,
	catalog *extpacks.EffectiveCatalog,
) (*toolschema.Config, map[string]map[string]any, bool, []AgentToolArgView) {
	schemas := host.Schemas
	if (schemas == nil || len(schemas.Tools) == 0) && catalog != nil {
		if loadedSchemas, err := loadToolSchemaCached(catalog); err == nil && loadedSchemas != nil {
			schemas = loadedSchemas
		}
	}
	effectiveSchemas := resolveProjectedToolSchemas(turn.ProjectedSchemas, profile, offered, schemas, externalExec, sessionMode == "ask")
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
	return schemas, effectiveSchemas, explicitProjected, toolViews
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
	schemas, effectiveSchemas, explicitProjected, toolViews := resolveReaderSchemasAndToolViews(
		host, turn, profile, offered, command.externalExec, sessionMode, catalog,
	)

	connects := command.mutation && command.externalExec
	canSpawnImpl, canSpawnWeb, canSpawnWorkers := deriveSpawnFactFlags(host, surfaceID, catalog)
	hasAnyGit := host.HasGit || host.HasAnyGitRoot
	canGitRead, canAnyGitRead, canGitCommit, canGitBisect := deriveOfferedGitFacts(host, hasAnyGit, reachHeld)
	canRequestGitRead, canRequestGitCommit, canRequestGitBisect := deriveLoadableGitFacts(
		host, rawCanRequest["command"], canGitRead, canGitCommit, canGitBisect, loadableHeld,
	)

	runnerSecretVariableTools, canNameSecretVariableContributors, secretProcessEnvAdmitted := secretVariableReaderFacts(
		offered, offeredSet, effectiveSchemas, command.externalExec,
	)
	deps := newFactToolRecorder(offeredSet)
	projectFileTools := offeredProjectFileTools(offeredSet)
	pageControlTools := enabledToolFamilyMembers(offeredSet, "page")
	retrievalTools := offeredRetrievalTools(offeredSet)
	scanDrilldownTools := scanDrilldownToolsForCheck(offeredSet)
	orientTools := orderedEnabledTools([]string{"pack_board", "list_dir"}, offeredSet)
	surveyRepoContributors := toolOrCommandProgramContributors(offeredSet, reachHeld, "survey_repo", "repo-map")
	summarizeContributors := toolOrCommandProgramContributors(offeredSet, reachHeld, "summarize", "summarize")
	var codeRewriteContributors []string
	if command.mutation {
		if raw := toolOrCommandProgramContributors(offeredSet, reachHeld, "code_rewrite", "code-rewrite"); len(raw) > 0 {
			codeRewriteContributors = append(raw, "command")
		}
	}

	f := ReaderFacts{
		CanAnyGitRead:                 deps.bool("can_any_git_read", canAnyGitRead, "command"),
		CanAskUserSecret:              deps.bool("can_ask_user_secret", offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"]), "ask_user"),
		CanNameSecretVariable:         deps.bool("can_name_secret_variable", len(canNameSecretVariableContributors) > 0, canNameSecretVariableContributors...),
		CanCommandExternalSelector:    deps.bool("can_command_external_selector", reachHeld[toolcontract.ReachCommandExternalExecSelector], "command"),
		CanCommandVerify:              deps.bool("can_command_verify", offeredSet["command"] && command.externalExec, "command"),
		CanGitBisect:                  deps.bool("can_git_bisect", canGitBisect, "command"),
		CanGitCommit:                  deps.bool("can_git_commit", canGitCommit, "command"),
		CanGitRead:                    deps.bool("can_git_read", canGitRead, "command"),
		CanOrient:                     deps.bool("can_orient", len(orientTools) > 0, orientTools...),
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
		CommandOnFloor:                deps.bool("command_on_floor", commandOnFloor, "command"),
		ExecutionMode:                 mode,
		HasAnyGitRoot:                 hasAnyGit,
		HasFileTools:                  deps.bool("has_file_tools", host.RootCount > 0 && len(projectFileTools) > 0, projectFileTools...),
		HasGit:                        host.HasGit,
		HasWorkspaceRoots:             host.RootCount > 0,
		IsCoordinator:                 isCoordinator,
		MoreToolsLoadable:             false,
		MultiRoot:                     host.RootCount > 1,
		NativeEditLimitMiB:            readcaps.MaxMutationBytes >> 20,
		OnWorkerBranch:                host.OnWorkerBranch,
		ProfileCommandMutation:        deps.bool("profile_command_mutation", command.mutation, "command"),
		ProfileCommandExternalExec:    deps.bool("profile_command_external_exec", command.externalExec, "command"),
		ProfileCommandNetworkEgress:   deps.bool("profile_command_network_egress", command.networkEgress, "command"),
		ProfileHasCodeRewrite:         deps.bool("profile_has_code_rewrite", len(codeRewriteContributors) > 0, codeRewriteContributors...),
		PythonResolvesSecrets:         deps.bool("python_resolves_secrets", host.PythonSession.RequestAuthority(offeredSet["python"], host.PythonServices, effects).ResolvesSecrets, "python"),
		ProfileHasManagedSecrets:      deps.bool("profile_has_managed_secrets", len(nativeSecretTools) > 0 && allPresent(nativeSecretTools, offeredSet), nativeSecretTools...),
		ProfileHasPageControls:        deps.bool("profile_has_page_controls", len(pageControlTools) > 0, pageControlTools...),
		ProfileHasRetrieval:           deps.bool("profile_has_retrieval", len(retrievalTools) > 0, retrievalTools...),
		ProfileHasScanDrilldown:       deps.bool("profile_has_scan_drilldown", len(scanDrilldownTools) > 0, scanDrilldownTools...),
		ProfileHasSummarize:           deps.bool("profile_has_summarize", len(summarizeContributors) > 0, summarizeContributors...),
		ProfileHasSurveyRepo:          deps.bool("profile_has_survey_repo", len(surveyRepoContributors) > 0, surveyRepoContributors...),
		ProfileHasTerminalCapture:     deps.bool("profile_has_terminal_capture", command.externalExec, "command"),
		ProfileCanParkCommand:         deps.bool("profile_can_park_command", toolschema.SchemaAcceptsField(effectiveSchemas["command"], "until_complete"), "command"),
		ProfileHasWriteTools:          deps.bool("profile_has_write_tools", len(writeTools) > 0, writeTools...),
		ProfileMutationCapable:        mutationCapable,
		ProgressGatedTools:            deps.tools("progress_gated_tools", progressGatedOfferedTools(offeredSet, command.mutation)),
		ProgressUngatedLifecycleTools: deps.tools("progress_ungated_lifecycle_tools", progress.UngatedLifecycleTools(offeredSet)),
		RecallMayWiden:                isCoordinator,
		ReviewsConfinedWrites:         host.ReviewsConfinedWrites,
		RootCount:                     host.RootCount,
		RunnerCapabilityRequestTools:  deps.tools("runner_capability_request_tools", projectedSchemaTools(offered, effectiveSchemas, "capability_request", true)),
		RunnerInlineWaitSeconds:       int(toolcontract.ProgramInlineWait / time.Second),
		RunnerParkSeconds:             int(toolcontract.ProgramParkThreshold / time.Second),
		RunnerDirectIPTools:           deps.tools("runner_direct_ip_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityDirectIP, "capability_request.direct_ip", connects)),
		RunnerHostResourcesTools:      deps.tools("runner_host_resources_tools", projectedSchemaTools(offered, effectiveSchemas, "capability_request.host_resources", false)),
		RunnerLocalListenTools:        deps.tools("runner_local_listen_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLocalListen, "capability_request.local_listen", connects)),
		RunnerLoopbackConnectTools:    deps.tools("runner_loopback_connect_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLoopbackConnect, "capability_request.loopback_connect", connects)),
		RunnerSecretUseTools:          deps.tools("runner_secret_use_tools", projectedSchemaTools(offered, effectiveSchemas, "secret_use", false)),
		RunnerSecretVariableTools:     deps.tools("runner_secret_variable_tools", runnerSecretVariableTools),
		SecretProcessEnvAdmitted:      deps.bool("secret_process_env_admitted", secretProcessEnvAdmitted, runnerSecretVariableTools...),
		RunnerSocketTools:             deps.tools("runner_socket_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilitySocket, "capability_request.socket_paths", connects)),
		RunnerSocksProxyTools:         deps.tools("runner_socks_proxy_tools", projectedSchemaTools(offered, effectiveSchemas, "socks_proxy", false)),
		RunnerWriteRootTools:          deps.tools("runner_write_root_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityWriteRoot, "capability_request.write_root", command.mutation && command.externalExec)),
		SessionMode:                   sessionMode,
		SessionScratchDir:             strings.TrimSpace(host.SessionScratchDir),
		SurfaceID:                     surfaceID,
		ToolCheckScanDrilldownTools:   deps.tools("tool_check_scan_drilldown_tools", scanDrilldownTools),
		ToolCheckSurveyTools:          deps.tools("tool_check_survey_tools", surveyTools),
		ToolCheckVerifyTools:          deps.tools("tool_check_verify_tools", verifyToolsForCheck(offeredSet, command.externalExec)),
		ToolCheckWriteTools:           deps.tools("tool_check_write_tools", writeTools),
		ToolProfile:                   profileID,
		WebSearchEnabled:              host.WebSearch,
	}

	if isCoordinator {
		if err := fillCoordinatorReaderFacts(host.Profiles, surfaceID, offered, requestable, offeredSet, command.mutation, command.externalExec, schemas, &f, deps); err != nil {
			return nil, nil, nil, err
		}
	} else {
		if err := fillWorkerReaderFacts(profile, offered, requestable, command.externalExec, toolViews, schemas, catalog, &f, deps); err != nil {
			return nil, nil, nil, err
		}
	}

	if err := populateReaderFamilyMaps(host.WebSearch, offeredSet, rawCanRequest, reachHeld, catalog, &f, deps); err != nil {
		return nil, nil, nil, err
	}
	return f.Map(), deps.deps, effectiveSchemas, nil
}

func secretVariableReaderFacts(
	offered []string,
	offeredSet map[string]bool,
	effectiveSchemas map[string]map[string]any,
	externalExec bool,
) ([]string, []string, bool) {
	runnerSecretVariableTools := make([]string, 0, 2)
	for _, tool := range offered {
		if tool == "command" || tool == "verify" {
			runnerSecretVariableTools = append(runnerSecretVariableTools, tool)
		}
	}
	var canNameSecretVariableContributors []string
	if offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"]) && toolschema.SchemaAcceptsField(effectiveSchemas["ask_user"], "secret.variable") {
		canNameSecretVariableContributors = append(canNameSecretVariableContributors, "ask_user")
	}
	if offeredSet["secret_generate"] && toolschema.SchemaAcceptsField(effectiveSchemas["secret_generate"], "variable") {
		canNameSecretVariableContributors = append(canNameSecretVariableContributors, "secret_generate")
	}
	secretProcessEnvAdmitted := len(runnerSecretVariableTools) > 0 && externalExec
	return runnerSecretVariableTools, canNameSecretVariableContributors, secretProcessEnvAdmitted
}

func populateReaderFamilyMaps(
	webSearch bool,
	offeredSet, rawCanRequest, reachHeld map[string]bool,
	catalog *extpacks.EffectiveCatalog,
	f *ReaderFacts,
	deps *factToolRecorder,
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
	for name, ok := range f.ProfileHas {
		if ok {
			deps.record("profile_has_"+name, name)
		}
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
		f.CanRun[name] = deps.bool("can_run."+name, toolcontract.CommandLanguageReachable(name, reachHeld), "command")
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
	deps *factToolRecorder,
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
	f.LaneSSyncTools = deps.tools("lane_s_sync_tools", LaneSyncTools(offered))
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
	fillVisualShowFacts(runOffered, requestable, f, deps)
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
	deps *factToolRecorder,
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
	fillVisualShowFacts(runOffered, requestable, f, deps)
	return nil
}

package prompts

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/editorturn"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
		FolderDatabase: true,
		HasGit:         true,
		WebSearch:      true,
		WorkerLeg:      profileID != CoordinatorProfileID && profileID != editorturn.ToolProfileID,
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
	view readerView,
	commandOnFloor bool,
	command commandFlags,
	schemas *toolschema.Config,
) (map[string]any, map[string][]string, *ReaderBindingSet, error) {
	offered, requestable := view.Offered, view.Requestable
	effectiveSchemas := view.Schemas.byTool
	profileID, surfaceID := turn.ProfileID, turn.SurfaceID
	isCoordinator := surfaceID != "" || profileID == CoordinatorProfileID
	role := ReaderRoleWorker
	if isCoordinator {
		role = ReaderRoleCoordinator
	}

	catalog := host.Catalog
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
	deps := newFactToolRecorder(offeredSet)
	rawCanRequest := requestableToolSet(offered, requestable)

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
	if err := publishTurnReaderScalars(buildPub, host, turn, profile, view.Mode, isCoordinator, offered, requestable, offeredSet, rawCanRequest, commandOnFloor, view.Effects, command, view.Held, effectiveSchemas, catalog, view.ReadableTables, deps); err != nil {
		return nil, nil, nil, err
	}

	if err := publishRoleReaderScalars(pub, isCoordinator, host.Profiles, profile, surfaceID, offered, requestable, offeredSet, command, schemas, effectiveSchemas, turn.ProjectedSchemas != nil, catalog, deps); err != nil {
		return nil, nil, nil, err
	}
	if err := publishAllReaderFamilies(pub, readerBindings.Vocabulary(), host.WebSearch, offeredSet, rawCanRequest, view.Held, view.ReadableTables, deps); err != nil {
		return nil, nil, nil, err
	}
	return pub.Project(), deps.deps, readerBindings, nil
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

// recordDatabaseFacts names the relation whose reach decides each fact that
// addresses the session records.
var recordDatabaseFacts = []struct {
	key      ReaderScalarKey[string]
	relation recordrelations.Name
}{
	{ReaderFactSessionRecords, recordrelations.Messages},
	{ReaderFactCoordinationRecords, recordrelations.Workers},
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
	readable []string,
	deps *factToolRecorder,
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
	runnerSecretVariableTools, canNameSecretVariableContributors, secretProcessEnvAdmitted := secretVariableReaderFacts(
		offered, offeredSet, effectiveSchemas, command.externalExec,
	)
	projectFileTools := offeredProjectFileTools(offeredSet)
	orientTools := orderedEnabledTools([]string{"list_dir"}, offeredSet)
	for _, fact := range recordDatabaseFacts {
		operand := ""
		if slices.Contains(readable, string(fact.relation)) {
			operand = host.RecordsDatabase
		}
		if err := PublishReaderScalar(buildPub, fact.key, operand); err != nil {
			return err
		}
	}
	if slices.Contains(readable, string(recordrelations.Workers)) {
		orientTools = append(orientTools, "command")
	}
	researchDepths, err := planResearchDepthRows()
	if err != nil {
		return err
	}

	if err := firstErr(
		PublishReaderScalar(buildPub, ReaderFactToolProfile, turn.ProfileID),
		PublishReaderScalar(buildPub, ReaderFactSurfaceID, turn.SurfaceID),
		PublishReaderScalar(buildPub, ReaderFactNativeEditLimitMiB, readcaps.MaxMutationBytes>>20),
		PublishReaderScalar(buildPub, ReaderFactRunnerInlineWaitSeconds, int(toolcontract.ProgramInlineWait/time.Second)),
		PublishReaderScalar(buildPub, ReaderFactRunnerParkSeconds, int(toolcontract.ProgramParkThreshold/time.Second)),
		PublishReaderScalar(buildPub, ReaderFactPlanStubHeadings, conditions.PlanStubHeadings()),
		PublishReaderScalar(buildPub, ReaderFactPlanResearchDepths, researchDepths),
		PublishReaderScalar(buildPub, ReaderFactHasWorkspaceRoots, host.RootCount > 0),
		PublishReaderScalar(buildPub, ReaderFactMultiRoot, host.RootCount > 1),
		PublishReaderScalar(buildPub, ReaderFactCommandExternalShown, !host.CommandExternalHidden),
		PublishReaderScalar(buildPub, ReaderFactIsCoordinator, isCoordinator),
		PublishReaderScalar(buildPub, ReaderFactExecutionMode, mode),
		PublishReaderScalar(buildPub, ReaderFactCommandOnFloor, deps.bool("command_on_floor", commandOnFloor, "command")),
		PublishReaderScalar(buildPub, ReaderFactHasFileTools, deps.bool("has_file_tools", host.RootCount > 0 && len(projectFileTools) > 0, projectFileTools...)),
		PublishReaderScalar(buildPub, ReaderFactMoreToolsLoadable, len(requestable) > 0),
		PublishReaderScalar(buildPub, ReaderFactRecallMayWiden, isCoordinator),
		PublishReaderScalar(buildPub, ReaderFactCanOrient, deps.bool("can_orient", len(orientTools) > 0, orientTools...)),
		PublishReaderScalar(buildPub, ReaderFactCanAskUserSecret, deps.bool("can_ask_user_secret", offeredSet["ask_user"] && toolschema.AskUserAcceptsSecret(effectiveSchemas["ask_user"]), "ask_user")),
		PublishReaderScalar(buildPub, ReaderFactCanNameSecretVariable, deps.bool("can_name_secret_variable", len(canNameSecretVariableContributors) > 0, canNameSecretVariableContributors...)),
		PublishReaderScalar(buildPub, ReaderFactCanCommandExternalSelector, deps.bool("can_command_external_selector", reachHeld[toolcontract.ReachCommandExternalExecSelector], "command")),
		PublishReaderScalar(buildPub, ReaderFactCanCommandVerify, deps.bool("can_command_verify", offeredSet["command"] && command.externalExec, "command")),
		PublishReaderScalar(buildPub, ReaderFactCanRequestCommandVerify, loadableCommand.externalExec),
		PublishReaderScalar(buildPub, ReaderFactCanGitRead, deps.bool("can_git_read", canGitRead, "command")),
		PublishReaderScalar(buildPub, ReaderFactCanAnyGitRead, deps.bool("can_any_git_read", canAnyGitRead, "command")),
		PublishReaderScalar(buildPub, ReaderFactCanGitCommit, deps.bool("can_git_commit", canGitCommit, "command")),
		PublishReaderScalar(buildPub, ReaderFactCanGitBisect, deps.bool("can_git_bisect", canGitBisect, "command")),
		PublishReaderScalar(buildPub, ReaderFactCanCommandFileSearch, deps.bool("can_command_file_search", host.RootCount > 0 && holdsAllCommandPrograms(reachHeld, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityFileSearch)...), "command")),
		PublishReaderScalar(buildPub, ReaderFactCanCommandProjectTags, deps.bool("can_command_project_tags", host.RootCount > 0 && holdsAllCommandPrograms(reachHeld, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityProjectTags)...) && !holdsAllCommandPrograms(reachHeld, "sqlite3"), "command")),
		PublishReaderScalar(buildPub, ReaderFactCanRequestGitRead, canRequestGitRead),
		PublishReaderScalar(buildPub, ReaderFactCanRequestGitCommit, canRequestGitCommit),
		PublishReaderScalar(buildPub, ReaderFactCanRequestGitBisect, canRequestGitBisect),
		PublishReaderScalar(buildPub, ReaderFactCanSpawnImplementer, canSpawnImpl),
		PublishReaderScalar(buildPub, ReaderFactCanSpawnWebResearch, canSpawnWeb),
		PublishReaderScalar(buildPub, ReaderFactCanSpawnWorkers, canSpawnWorkers),
	); err != nil {
		return err
	}

	return publishProfileAndRunnerScalars(buildPub, host, turn.ProjectedSchemas != nil, offered, requestable, offeredSet, effects, command, reachHeld, effectiveSchemas, runnerSecretVariableTools, secretProcessEnvAdmitted, deps)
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
	deps *factToolRecorder,
) error {
	writeTools := orderedEnabledTools(nativeWriteTools, offeredSet)
	runnerMutates := commandEffectFlags(true, effects).mutation
	if offeredSet[toolcontract.ToolPython] && runnerMutates {
		writeTools = append([]string{toolcontract.ToolPython}, writeTools...)
	}
	if command.mutation {
		writeTools = append([]string{toolcontract.ToolCommand}, writeTools...)
	}
	pageControlTools := enabledToolFamilyMembers(offeredSet, "page")
	retrievalTools := offeredRetrievalTools(offeredSet)
	scanDrilldownTools := scanDrilldownToolsForCheck(offeredSet)
	surveyRepoContributors := toolOrCommandProgramContributors(offeredSet, reachHeld, "survey_repo", "repo-map")
	summarizeContributors := toolOrCommandProgramContributors(offeredSet, reachHeld, "summarize", "summarize")
	var codeRewriteContributors []string
	if command.mutation {
		codeRewriteContributors = toolOrCommandProgramContributors(offeredSet, reachHeld, "code_rewrite", "code-rewrite")
		if len(codeRewriteContributors) > 0 {
			codeRewriteContributors = append(codeRewriteContributors, "command")
		}
	}
	var privateTmpPrograms []string
	if !command.mutation {
		privateTmpPrograms = toolcontract.PortablePythonPrograms(reachHeld)
	}
	deps.bool("private_tmp_programs", len(privateTmpPrograms) > 0, "command")
	surveyTools := orderedEnabledTools(surveyToolDisplayOrder, offeredSet)
	allReachable := toolNameSet(append(slices.Clone(offered), requestable...))
	mutationCapable := toolSetMutationCapable(allReachable, runnerMutates)
	connects := command.mutation && command.externalExec
	localListenTools := runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLocalListen, "capability_request.local_listen", connects)
	loopbackConnectTools := runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityLoopbackConnect, "capability_request.loopback_connect", connects)
	producesVisual := command.externalExec || anyOfferedInClass(offeredSet, toolcontract.ClassProducesVisual)

	return firstErr(
		PublishReaderScalar(buildPub, ReaderFactProfileCommandMutation, deps.bool("profile_command_mutation", command.mutation, "command")),
		PublishReaderScalar(buildPub, ReaderFactProfileCommandExternalExec, deps.bool("profile_command_external_exec", command.externalExec, "command")),
		PublishReaderScalar(buildPub, ReaderFactProfileCommandNetworkEgress, deps.bool("profile_command_network_egress", command.networkEgress, "command")),
		PublishReaderScalar(buildPub, ReaderFactTokenSessionOwnedProcessControl, deps.bool("token_session_owned_process_control", command.stopsJobs, "command")),
		PublishReaderScalar(buildPub, ReaderFactProfileHasCodeRewrite, deps.bool("profile_has_code_rewrite", len(codeRewriteContributors) > 0, codeRewriteContributors...)),
		PublishReaderScalar(buildPub, ReaderFactPythonResolvesSecrets, deps.bool("python_resolves_secrets", host.PythonSession.RequestAuthority(offeredSet["python"], host.PythonServices, effects).ResolvesSecrets, "python")),
		PublishReaderScalar(buildPub, ReaderFactProfileHasManagedSecrets, deps.bool("profile_has_managed_secrets", len(nativeSecretTools) > 0 && allPresent(nativeSecretTools, offeredSet), nativeSecretTools...)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasPageControls, deps.bool("profile_has_page_controls", len(pageControlTools) > 0, pageControlTools...)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasRetrieval, deps.bool("profile_has_retrieval", len(retrievalTools) > 0, retrievalTools...)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasScanDrilldown, deps.bool("profile_has_scan_drilldown", len(scanDrilldownTools) > 0, scanDrilldownTools...)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasSummarize, deps.bool("profile_has_summarize", len(summarizeContributors) > 0, summarizeContributors...)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasSurveyRepo, deps.bool("profile_has_survey_repo", len(surveyRepoContributors) > 0, surveyRepoContributors...)),
		PublishReaderScalar(buildPub, ReaderFactProfileHasTerminalCapture, deps.bool("profile_has_terminal_capture", command.externalExec, "command")),
		PublishReaderScalar(buildPub, ReaderFactProfileProducesVisual, producesVisual),
		PublishReaderScalar(buildPub, ReaderFactProgramLocalListen, anyToolInClass(localListenTools, toolcontract.ClassProgramExecution)),
		PublishReaderScalar(buildPub, ReaderFactProgramLoopbackConnect, anyToolInClass(loopbackConnectTools, toolcontract.ClassProgramExecution)),
		PublishReaderScalar(buildPub, ReaderFactProfileCanParkCommand, deps.bool("profile_can_park_command", toolschema.SchemaAcceptsField(effectiveSchemas["command"], "until_complete"), "command")),
		PublishReaderScalar(buildPub, ReaderFactProfileHasWriteTools, deps.bool("profile_has_write_tools", len(writeTools) > 0, writeTools...)),
		PublishReaderScalar(buildPub, ReaderFactProfileMutationCapable, mutationCapable),
		PublishReaderScalar(buildPub, ReaderFactPrivateTmpPrograms, privateTmpPrograms),
		PublishReaderScalar(buildPub, ReaderFactProgressGatedTools, deps.tools("progress_gated_tools", progressGatedOfferedTools(offeredSet, command.mutation))),
		PublishReaderScalar(buildPub, ReaderFactProgressUngatedLifecycleTools, deps.tools("progress_ungated_lifecycle_tools", progress.UngatedLifecycleTools(offeredSet))),
		PublishReaderScalar(buildPub, ReaderFactRunnerCapabilityRequestTools, deps.tools("runner_capability_request_tools", projectedSchemaTools(offered, effectiveSchemas, "capability_request", true))),
		PublishReaderScalar(buildPub, ReaderFactRunnerDirectIPTools, deps.tools("runner_direct_ip_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityDirectIP, "capability_request.direct_ip", connects))),
		PublishReaderScalar(buildPub, ReaderFactRunnerHostResourcesTools, deps.tools("runner_host_resources_tools", projectedSchemaTools(offered, effectiveSchemas, "capability_request.host_resources", false))),
		PublishReaderScalar(buildPub, ReaderFactRunnerLocalListenTools, deps.tools("runner_local_listen_tools", localListenTools)),
		PublishReaderScalar(buildPub, ReaderFactRunnerLoopbackConnectTools, deps.tools("runner_loopback_connect_tools", loopbackConnectTools)),
		PublishReaderScalar(buildPub, ReaderFactRunnerSecretUseTools, deps.tools("runner_secret_use_tools", projectedSchemaTools(offered, effectiveSchemas, "secret_use", false))),
		PublishReaderScalar(buildPub, ReaderFactRunnerSecretVariableTools, deps.tools("runner_secret_variable_tools", runnerSecretVariableTools)),
		PublishReaderScalar(buildPub, ReaderFactSecretProcessEnvAdmitted, deps.bool("secret_process_env_admitted", secretProcessEnvAdmitted, runnerSecretVariableTools...)),
		PublishReaderScalar(buildPub, ReaderFactRunnerSocketTools, deps.tools("runner_socket_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilitySocket, "capability_request.socket_paths", connects))),
		PublishReaderScalar(buildPub, ReaderFactRunnerSocksProxyTools, deps.tools("runner_socks_proxy_tools", projectedSchemaTools(offered, effectiveSchemas, "socks_proxy", false))),
		PublishReaderScalar(buildPub, ReaderFactRunnerWriteRootTools, deps.tools("runner_write_root_tools", runnerCapabilityTools(offered, effectiveSchemas, explicitProjected, toolcontract.CapabilityWriteRoot, "capability_request.write_root", command.mutation && command.externalExec))),
		PublishReaderScalar(buildPub, ReaderFactToolCheckScanDrilldownTools, deps.tools("tool_check_scan_drilldown_tools", scanDrilldownTools)),
		PublishReaderScalar(buildPub, ReaderFactToolCheckSurveyTools, deps.tools("tool_check_survey_tools", surveyTools)),
		PublishReaderScalar(buildPub, ReaderFactToolCheckVerifyTools, deps.tools("tool_check_verify_tools", verifyToolsForCheck(offeredSet, command.externalExec))),
		PublishReaderScalar(buildPub, ReaderFactToolCheckWriteTools, deps.tools("tool_check_write_tools", writeTools)),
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
	deps *factToolRecorder,
) error {
	runOffered := offered
	if !command.externalExec {
		runOffered = filterToolName(offered, "command")
	}
	visPub, err := pub.ForSource(readerSourceVisualShow)
	if err != nil {
		return err
	}
	if err := publishVisualShowFacts(visPub, runOffered, requestable, deps); err != nil {
		return err
	}
	if isCoordinator {
		coordPub, err := pub.ForSource(readerSourceCoordinatorFacts)
		if err != nil {
			return err
		}
		return publishCoordinatorReaderFacts(coordPub, profiles, surfaceID, offered, requestable, offeredSet, command.mutation, schemas, deps)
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
) ([]string, []string, bool) {
	runnerSecretVariableTools := make([]string, 0, 2)
	for _, tool := range offered {
		if contract, ok := toolcontract.Lookup(tool); ok && contract.SecretReferenceSurface == toolcontract.SecretSurfaceCommand {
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

func publishCoordinatorReaderFacts(
	coordPub *ReaderSourcePublisher,
	profiles []sandbox.ToolProfile,
	surfaceID string,
	offered, requestable []string,
	offeredSet map[string]bool,
	commandMutates bool,
	schemas *toolschema.Config,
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
		cv = CoordinatorSurfaceCardVars(card, offered, commandMutates)
	}
	return firstErr(
		PublishReaderScalar(coordPub, ReaderFactReadGlobs, scopeData.ReadGlobs),
		PublishReaderScalar(coordPub, ReaderFactWriteGlobs, scopeData.WriteGlobs),
		PublishReaderScalar(coordPub, ReaderFactLaneSSyncTools, deps.tools("lane_s_sync_tools", LaneSyncTools(offered))),
		PublishReaderScalar(coordPub, ReaderFactVisualReviewCadence, "on_request"),
		PublishReaderScalar(coordPub, ReaderFactRequestableCapabilities, reqCaps),
		PublishReaderScalar(coordPub, ReaderFactSurfaceCardLabel, cv.Label),
		PublishReaderScalar(coordPub, ReaderFactSurfaceCardRule, cv.Rule),
		PublishReaderScalar(coordPub, ReaderFactSurfacePublishesText, cv.PublishesText),
		PublishReaderScalar(coordPub, ReaderFactCardMayEdit, cv.MayEdit),
		PublishReaderScalar(coordPub, ReaderFactCardMayRun, cv.MayRun),
		PublishReaderScalar(coordPub, ReaderFactCardMayDispatch, cv.MayDispatch),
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
		if hints, err := loadHintCodeRowsCached(catalog); err == nil {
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
		PublishReaderScalar(workerPub, ReaderFactCardOnlyTools, []string(nil)),
		PublishReaderScalar(workerPub, ReaderFactAgentTools, toolsCtx),
		PublishReaderScalar(workerPub, ReaderFactWorkerCheckIns, CheckInVars(CheckIns(slices.Concat(offered, requestable)))),
		PublishReaderScalar(workerPub, ReaderFactRejectCodes, codesCtx),
	)
}

// planResearchDepthRows are the research depths a plan may declare.
func planResearchDepthRows() ([]map[string]any, error) {
	depth, ok := conditions.PlanBlueprintField(conditions.ResearchDepthFieldKey)
	if !ok {
		return nil, fmt.Errorf("plan blueprint declares no %s", conditions.ResearchDepthFieldKey)
	}
	rows := make([]map[string]any, 0, len(depth.Values))
	for _, value := range depth.Values {
		rows = append(rows, map[string]any{"id": value.ID, "choose_when": value.ChooseWhen})
	}
	return rows, nil
}

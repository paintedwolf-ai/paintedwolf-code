package prompts

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

var (
	nativeToolFamiliesOnce   sync.Once
	nativeMutationTools      []string
	nativeWriteTools         []string
	nativeSecretTools        []string
	nativeProgressGatedTools []string
	nativeOperationSet       map[string]bool
	commandGatedByOperations bool
)

func loadNativeToolFamilies() {
	nativeToolFamiliesOnce.Do(func() {
		cfg, err := nativemanifest.Load()
		if err != nil {
			return
		}
		nativeOperationSet = make(map[string]bool, len(cfg.AllOperations()))
		for _, name := range cfg.AllOperations() {
			nativeOperationSet[name] = true
		}
		nativeMutationTools = cfg.WorkerBranchTools()
		for _, name := range cfg.Group("filesystem") {
			if !toolcontract.CommandFormTool(name) {
				nativeWriteTools = append(nativeWriteTools, name)
			}
		}
		for _, name := range cfg.AllTools() {
			contract, ok := toolcontract.Lookup(name)
			if !ok {
				continue
			}
			if contract.Owner == "secrets" {
				nativeSecretTools = append(nativeSecretTools, name)
			}
		}
		for _, name := range progress.GatedToolOrder() {
			if cfg.HasOperation(name) {
				commandGatedByOperations = true
				continue
			}
			nativeProgressGatedTools = append(nativeProgressGatedTools, name)
		}
	})
}

func orderedEnabledTools(order []string, enabled map[string]bool) []string {
	var out []string
	for _, name := range order {
		if enabled[name] {
			out = append(out, name)
		}
	}
	return out
}

var (
	currentToolNamesOnce sync.Once
	currentToolNamesList []string
)

// currentToolNames lists every tool declared by a stock profile or the manifest.
// Operations are excluded: agents cannot call them as tools.
func currentToolNames() []string {
	currentToolNamesOnce.Do(func() {
		var names []string
		if cfg, err := nativemanifest.Load(); err == nil {
			names = append(names, cfg.AllTools()...)
			names = append(names, cfg.HostProducedTools...)
		}
		if profiles, err := declaredToolProfiles(nil); err == nil {
			for _, profile := range profiles {
				for name := range profile.Tools {
					if toolschema.ValidToolName(name) {
						names = append(names, name)
					}
				}
			}
		}
		currentToolNamesList = names
	})
	return currentToolNamesList
}

func holdsAllCommandPrograms(held map[string]bool, programs ...string) bool {
	if !held["command"] {
		return false
	}
	for _, p := range programs {
		if !toolcontract.CommandLanguageReachable(p, held) {
			return false
		}
	}
	return true
}

func deriveOfferedGitFacts(
	in HostFacts,
	hasAnyGit bool,
	held map[string]bool,
) (canGitRead, canAnyGitRead, canGitCommit, canGitBisect bool) {
	if in.OnWorkerBranch {
		return false, false, false, false
	}
	readFormsReachable := holdsAllCommandPrograms(held, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityGitRead)...)
	canGitRead = in.HasGit && readFormsReachable
	canAnyGitRead = hasAnyGit && readFormsReachable
	if !in.HasGit {
		return canGitRead, canAnyGitRead, false, false
	}
	canGitCommit = holdsAllCommandPrograms(held, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityGitCommit)...)
	canGitBisect = held[toolcontract.ReachCommandExternalExec] && holdsAllCommandPrograms(held, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityGitBisect)...)
	return canGitRead, canAnyGitRead, canGitCommit, canGitBisect
}

func deriveLoadableGitFacts(
	in HostFacts,
	canRequestCommand, canGitRead, canGitCommit, canGitBisect bool,
	loadableHeld map[string]bool,
) (canRequestGitRead, canRequestGitCommit, canRequestGitBisect bool) {
	if !in.HasGit || in.OnWorkerBranch || !canRequestCommand {
		return false, false, false
	}
	canRequestGitRead = !canGitRead && holdsAllCommandPrograms(loadableHeld, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityGitRead)...)
	canRequestGitCommit = !canGitCommit && holdsAllCommandPrograms(loadableHeld, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityGitCommit)...)
	canRequestGitBisect = !canGitBisect &&
		loadableHeld[toolcontract.ReachCommandExternalExec] &&
		holdsAllCommandPrograms(loadableHeld, toolcontract.CapabilityGroupCommands(toolcontract.CapabilityGitBisect)...)
	return canRequestGitRead, canRequestGitCommit, canRequestGitBisect
}

func resolveProjectedToolSchemas(
	projected map[string]map[string]any,
	profile sandbox.ToolProfile,
	offered []string,
	schemas *toolschema.Config,
	commandExternalExec bool,
	askMode bool,
) map[string]map[string]any {
	out := make(map[string]map[string]any, len(offered))
	// An explicitly supplied projection map freezes tool schemas; missing entries
	// certify zero schema fields instead of falling back to the raw catalog.
	if projected != nil {
		for _, name := range offered {
			if explicit, ok := projected[name]; ok && explicit != nil {
				out[name] = explicit
			}
		}
		return out
	}
	canPark := toolschema.CanParkCommand(profile.ID, toolNameSet(offered)[toolcontract.ToolWait], profile.WaitConditions)
	for _, name := range offered {
		if schemas == nil {
			continue
		}
		meta, ok := schemas.ToolMeta(name)
		if !ok {
			continue
		}
		out[name] = toolschema.ProjectToolArgsSchema(name, meta.ArgsSchema, toolschema.ProjectOptions{
			CommandReadOnly:     name == toolcontract.ToolCommand && !commandExternalExec,
			CommandHideProgress: !slices.Contains(offered, toolcontract.ToolUpdateProgress),
			PruneWaitConditions: name == toolcontract.ToolWait,
			WaitConditions:      profile.WaitConditions,
			AskMode:             askMode,
		})
		if name == toolcontract.ToolCommand && !canPark {
			out[name] = toolschema.PruneCommandParkSchema(out[name])
		}
	}
	return out
}

func runnerCapabilityTools(
	offered []string,
	projectedSchemas map[string]map[string]any,
	explicitProjected bool,
	cap toolcontract.Capability,
	fieldPath string,
	commandAllowed bool,
) []string {
	var tools []string
	for _, offeredTool := range offered {
		if offeredTool == toolcontract.ToolCommand && !commandAllowed {
			continue
		}
		if multiRoot, ok := toolcontract.MultiRootOf(offeredTool); !ok || multiRoot != toolcontract.MultiRootCommand {
			continue
		}
		contract, ok := toolcontract.Lookup(offeredTool)
		if !ok || !contract.Supports(cap) {
			continue
		}
		if fieldPath != "" {
			if explicitProjected {
				proj, hasProj := projectedSchemas[offeredTool]
				if !hasProj || !toolschema.SchemaAcceptsField(proj, fieldPath) {
					continue
				}
			} else if len(projectedSchemas) > 0 {
				if proj, hasProj := projectedSchemas[offeredTool]; hasProj && !toolschema.SchemaAcceptsField(proj, fieldPath) {
					continue
				}
			}
		}
		tools = append(tools, offeredTool)
	}
	return tools
}

func projectedSchemaTools(
	offered []string,
	projectedSchemas map[string]map[string]any,
	fieldPath string,
	runnerOnly bool,
) []string {
	if len(projectedSchemas) == 0 {
		return nil
	}
	var out []string
	for _, offeredTool := range offered {
		if runnerOnly {
			if multiRoot, ok := toolcontract.MultiRootOf(offeredTool); !ok || multiRoot != toolcontract.MultiRootCommand {
				continue
			}
		}
		proj, ok := projectedSchemas[offeredTool]
		if !ok {
			continue
		}
		if toolschema.SchemaAcceptsField(proj, fieldPath) {
			out = append(out, offeredTool)
		}
	}
	return out
}

func toolViewNames(views []AgentToolArgView) []string {
	out := make([]string, 0, len(views))
	for _, view := range views {
		out = append(out, view.Name)
	}
	return out
}

// ProfileMutationCapable reports whether a surface can change the tree.
func ProfileMutationCapable(data AgentToolSurfaceData) bool {
	enabled := toolNameSet(append(toolViewNames(data.Tools), requestableToolNames(data.Requestable)...))
	return toolSetMutationCapable(enabled, commandEffectFlags(true, data.CommandEffects).mutation)
}

// IsCoordinatorSurfaceID reports whether id is a declared coordinator turn surface.
func IsCoordinatorSurfaceID(id string) bool {
	_, err := loadCoordinatorSurfaceRow(id)
	return err == nil
}

func toolSetMutationCapable(enabled map[string]bool, runnerMutates bool) bool {
	loadNativeToolFamilies()
	for _, name := range nativeMutationTools {
		if !runnerMutates && (name == toolcontract.ToolCommand || name == toolcontract.ToolPython) {
			continue
		}
		if enabled[name] && !strings.HasSuffix(name, "*") {
			return true
		}
	}
	return false
}

func loadAgentSurfaceForCheckWithCatalog(catalog *extpacks.EffectiveCatalog, agentType string) (AgentToolSurfaceData, []sandbox.ToolProfile, string, bool, error) {
	agentType = strings.TrimSpace(agentType)
	if agentType == "" {
		return AgentToolSurfaceData{}, nil, "", false, nil
	}
	if catalog == nil {
		var err error
		if catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return AgentToolSurfaceData{}, nil, "", false, err
		}
	}
	defs, err := agentdef.LoadEffectiveWithCatalog(catalog)
	if err != nil {
		return AgentToolSurfaceData{}, nil, "", false, err
	}
	profileID := ""
	for _, d := range defs {
		if d.ID == agentType {
			profileID = strings.TrimSpace(d.ToolProfile)
			break
		}
	}
	if profileID == "" {
		return AgentToolSurfaceData{}, nil, "", false, nil
	}
	profiles, err := declaredToolProfiles(catalog)
	if err != nil {
		return AgentToolSurfaceData{}, nil, profileID, false, err
	}
	surface, err := LoadAgentToolSurface(profileID, nil, nil, nil, nil, profiles)
	if err != nil {
		return AgentToolSurfaceData{}, profiles, profileID, false, fmt.Errorf("load tool surface for agent %q (profile %q): %w", agentType, profileID, err)
	}
	return surface, profiles, profileID, true, nil
}

type agentSurfaceCheckEntry struct {
	mutationCapable    bool
	surveysProjectTree bool
	ok                 bool
}

var (
	agentSurfaceCheckMu    sync.RWMutex
	agentSurfaceCheckCache = map[string]agentSurfaceCheckEntry{}
)

func cachedAgentSurfaceChecksWithCatalog(catalog *extpacks.EffectiveCatalog, agentType string) (agentSurfaceCheckEntry, error) {
	agentType = strings.TrimSpace(agentType)
	if agentType == "" {
		return agentSurfaceCheckEntry{}, nil
	}
	if catalog == nil {
		var err error
		if catalog, err = extpacks.CatalogForConsumers(); err != nil {
			return agentSurfaceCheckEntry{}, err
		}
	}
	key := catalogRevisionKey(catalog) + "\x00" + agentType
	agentSurfaceCheckMu.RLock()
	if entry, found := agentSurfaceCheckCache[key]; found {
		agentSurfaceCheckMu.RUnlock()
		return entry, nil
	}
	agentSurfaceCheckMu.RUnlock()

	surface, _, _, ok, err := loadAgentSurfaceForCheckWithCatalog(catalog, agentType)
	if err != nil {
		return agentSurfaceCheckEntry{}, err
	}
	entry := agentSurfaceCheckEntry{ok: ok}
	if ok {
		entry.mutationCapable = ProfileMutationCapable(surface)
		entry.surveysProjectTree = ProfileSurveysProjectTree(surface)
	}
	agentSurfaceCheckMu.Lock()
	if len(agentSurfaceCheckCache) >= 256 {
		agentSurfaceCheckCache = map[string]agentSurfaceCheckEntry{}
	}
	agentSurfaceCheckCache[key] = entry
	agentSurfaceCheckMu.Unlock()
	return entry, nil
}

func cachedAgentSurfaceChecks(agentType string) agentSurfaceCheckEntry {
	entry, _ := cachedAgentSurfaceChecksWithCatalog(nil, agentType)
	return entry
}

// AgentMutationCapable resolves an agent's mutation capability.
func AgentMutationCapable(agentType string) (capable bool, ok bool) {
	entry := cachedAgentSurfaceChecks(agentType)
	return entry.mutationCapable, entry.ok
}

// ToolProfileMutationCapable reports ProfileMutationCapable for one tool profile.
func ToolProfileMutationCapable(profile sandbox.ToolProfile) bool {
	if strings.TrimSpace(profile.ID) == "" {
		return false
	}
	return toolSetMutationCapable(profile.Tools, commandEffectFlags(true, profile.CommandEffects).mutation)
}

// surveyTools returns the enabled tools that read project files. A command
// scoped to host records reads none.
func surveyTools(enabled map[string]bool, scope recordrelations.CommandScope) []string {
	if scope == recordrelations.CommandScopeRecords {
		return nil
	}
	return orderedEnabledTools([]string{toolcontract.ToolCommand}, enabled)
}

// ProfileSurveysProjectTree reports whether a surface can survey the tree.
func ProfileSurveysProjectTree(data AgentToolSurfaceData) bool {
	enabled := toolNameSet(append(toolViewNames(data.Tools), requestableToolNames(data.Requestable)...))
	return len(surveyTools(enabled, data.CommandScope)) > 0
}

// AgentSurveysProjectTree resolves an agent's tree-survey capability.
func AgentSurveysProjectTree(agentType string) (surveys bool, ok bool) {
	entry := cachedAgentSurfaceChecks(agentType)
	return entry.surveysProjectTree, entry.ok
}

// AgentRunsWithoutWorkspace accepts agents with no tree capability.
func AgentRunsWithoutWorkspace(agentType string) bool {
	entry := cachedAgentSurfaceChecks(agentType)
	return !entry.ok || (!entry.mutationCapable && !entry.surveysProjectTree)
}

// KeepSpawnAgentOnEmptyRepo filters survey-only workers from empty projects.
func KeepSpawnAgentOnEmptyRepo(agentType string) bool {
	entry := cachedAgentSurfaceChecks(agentType)
	return !entry.ok || entry.mutationCapable || !entry.surveysProjectTree
}

func verifyToolsForCheck(enabled map[string]bool, commandRuns bool) []string {
	var out []string
	if commandRuns {
		out = append(out, "command")
	}
	if enabled["verify"] {
		out = append(out, "verify")
	}
	return out
}

func scanDrilldownToolsForCheck(enabled map[string]bool) []string {
	var out []string
	for _, name := range toolcontract.ClassMembers(toolcontract.ClassScanDrilldown) {
		if enabled[name] {
			out = append(out, name)
		}
	}
	return out
}

// offeredRetrievalTools returns the sorted offered tools that can import content.
func offeredRetrievalTools(enabled map[string]bool) []string {
	var out []string
	for name, on := range enabled {
		if on && ingestion.IsRetrievalTool(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func progressGatedOfferedTools(enabled map[string]bool, commandMutates bool) []string {
	loadNativeToolFamilies()
	var out []string
	if commandMutates && commandGatedByOperations && enabled["command"] {
		out = append(out, "command")
	}
	return append(out, orderedEnabledTools(nativeProgressGatedTools, enabled)...)
}

func enabledToolFamilyMembers(enabled map[string]bool, family string) []string {
	var out []string
	for name, on := range enabled {
		if on {
			if got, ok := toolcontract.FamilyOf(name); ok && got == family {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

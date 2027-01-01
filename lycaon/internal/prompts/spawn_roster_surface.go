package prompts

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// The built-in commands whose admission decides a download and a clone.
const (
	downloadCommand = "curl"
	cloneCommand    = "git clone"
)

// SpawnAgentView is one worker row exposed to the coordinator.
type SpawnAgentView struct {
	ID           string
	Name         string
	Description  string
	ToolProfile  string
	EnabledTools []string
	DeniedTools  []string
	CanEdit      bool
	CanCommand   bool
	// RunsPrograms reports whether the agent may start installed programs, not
	// only the built-in ones.
	RunsPrograms bool
	// Downloads and Clones report whether command admits a download and a clone
	// of a repository.
	Downloads bool
	Clones    bool
	// ReadsProject reports whether the agent holds any tool that reads project files.
	ReadsProject bool
	// Delegates reports whether the agent may dispatch work.
	Delegates bool
	// SurfaceVariable reports whether the active surface supplies its tools.
	SurfaceVariable bool
	// CheckIns are the agent's tools that reach the coordinator.
	CheckIns []CheckIn
}

// SpawnRosterData is the coordinator's effective spawn roster.
type SpawnRosterData struct {
	SpawnAgents        []SpawnAgentView
	NotSpawnableAgents []SpawnAgentView
	MaxInFlight        int
}

// SpawnToolSurface supplies a variable agent's callable tools and command effects.
type SpawnToolSurface struct {
	Tools          []string
	CommandEffects toolcontract.CommandEffects
}

// LoadSpawnRosterSurface uses committed device state when no catalog is supplied.
func LoadSpawnRosterSurface(allowedAgentIDs []string, maxInFlight int, surfaceTools map[string]SpawnToolSurface, catalog *extpacks.EffectiveCatalog, profiles []sandbox.ToolProfile) (SpawnRosterData, error) {
	if catalog == nil {
		resolved, err := extpacks.CatalogForConsumers()
		if err != nil {
			return SpawnRosterData{}, err
		}
		catalog = resolved
	}
	allAgents, err := agentdef.LoadEffectiveWithCatalog(catalog)
	if err != nil {
		return SpawnRosterData{}, err
	}
	if len(allAgents) == 0 {
		return SpawnRosterData{}, fmt.Errorf("no agent profiles found in effective catalog")
	}
	byID := make(map[string]agentdef.Profile, len(allAgents))
	for _, a := range allAgents {
		byID[a.ID] = a
	}

	if len(profiles) == 0 {
		return SpawnRosterData{}, fmt.Errorf("tool profiles required")
	}
	profileByID := make(map[string]sandbox.ToolProfile, len(profiles))
	for _, p := range profiles {
		profileByID[p.ID] = p
	}

	allowedSet := make(map[string]struct{}, len(allowedAgentIDs))
	spawnAgents := make([]SpawnAgentView, 0, len(allowedAgentIDs))
	for _, id := range allowedAgentIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		agent, ok := byID[id]
		if !ok {
			return SpawnRosterData{}, fmt.Errorf("spawn allowlist agent %q not found in stock agents", id)
		}
		view, err := spawnAgentView(agent, profileByID, surfaceTools)
		if err != nil {
			return SpawnRosterData{}, err
		}
		spawnAgents = append(spawnAgents, view)
		allowedSet[id] = struct{}{}
	}

	notSpawnable := make([]SpawnAgentView, 0)
	for _, agent := range allAgents {
		if _, ok := allowedSet[agent.ID]; ok {
			continue
		}
		view, err := spawnAgentView(agent, profileByID, surfaceTools)
		if err != nil {
			return SpawnRosterData{}, err
		}
		notSpawnable = append(notSpawnable, view)
	}
	sort.Slice(notSpawnable, func(i, j int) bool { return notSpawnable[i].ID < notSpawnable[j].ID })

	if maxInFlight <= 0 {
		maxInFlight = spawn.MaxInFlightTaskWorkers
	}
	return SpawnRosterData{
		SpawnAgents:        spawnAgents,
		NotSpawnableAgents: notSpawnable,
		MaxInFlight:        maxInFlight,
	}, nil
}

func spawnAgentView(
	agent agentdef.Profile,
	profiles map[string]sandbox.ToolProfile,
	surfaceTools map[string]SpawnToolSurface,
) (SpawnAgentView, error) {
	tp := strings.TrimSpace(agent.ToolProfile)
	prof, ok := profiles[tp]
	if !ok {
		return SpawnAgentView{}, fmt.Errorf("agent %q: tool_profile %q not found", agent.ID, tp)
	}
	if tools, variable := surfaceTools[agent.ID]; variable {
		return surfaceVariableAgentView(agent, tp, tools), nil
	}
	enabled := enabledToolNames(prof)
	denied := append([]string(nil), prof.DenyTools...)
	sort.Strings(denied)
	command := commandEffectFlags(prof.Tools["command"], prof.CommandEffects)
	held := readerProfileHeldSet(prof, prof.Tools, prof.CommandEffects, false)
	return SpawnAgentView{
		ID:           agent.ID,
		Name:         strings.TrimSpace(agent.Name),
		Description:  strings.TrimSpace(agent.Description),
		ToolProfile:  tp,
		EnabledTools: enabled,
		DeniedTools:  denied,
		CanEdit:      ToolProfileMutationCapable(prof),
		CanCommand:   prof.Tools["command"],
		RunsPrograms: command.externalExec,
		Downloads:    toolcontract.CommandLanguageReachable(downloadCommand, held),
		Clones:       toolcontract.CommandLanguageReachable(cloneCommand, held),
		ReadsProject: len(orderedEnabledTools(surveyToolDisplayOrder, prof.Tools)) > 0,
		CheckIns:     CheckIns(enabled),
	}, nil
}

// A surface-variable agent takes its tools from the turn surface, so no profile deny list applies.
func surfaceVariableAgentView(agent agentdef.Profile, toolProfile string, surface SpawnToolSurface) SpawnAgentView {
	tools := surface.Tools
	set := make(map[string]bool, len(tools))
	enabled := make([]string, 0, len(tools))
	for _, name := range tools {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		set[name] = true
		enabled = append(enabled, name)
	}
	sort.Strings(enabled)
	held := readerProfileHeldSet(sandbox.ToolProfile{}, set, surface.CommandEffects, false)
	return SpawnAgentView{
		ID:              agent.ID,
		Name:            strings.TrimSpace(agent.Name),
		Description:     strings.TrimSpace(agent.Description),
		ToolProfile:     toolProfile,
		EnabledTools:    enabled,
		CanEdit:         set["restore_version"] || commandEffectFlags(set["command"] || set["python"], surface.CommandEffects).mutation,
		CanCommand:      set["command"],
		RunsPrograms:    commandEffectFlags(set["command"], surface.CommandEffects).externalExec,
		Downloads:       toolcontract.CommandLanguageReachable(downloadCommand, held),
		Clones:          toolcontract.CommandLanguageReachable(cloneCommand, held),
		ReadsProject:    len(orderedEnabledTools(surveyToolDisplayOrder, set)) > 0,
		Delegates:       set["task"] || set["instruct_worker"],
		SurfaceVariable: true,
	}
}

func enabledToolNames(prof sandbox.ToolProfile) []string {
	enabled := make([]string, 0, len(prof.Tools))
	for name, ok := range prof.Tools {
		if ok {
			enabled = append(enabled, name)
		}
	}
	sort.Strings(enabled)
	return enabled
}

// SpawnRosterTemplateVars builds the visible spawn roster.
func SpawnRosterTemplateVars(data SpawnRosterData, excludedDisclosures []SpawnAgentView) map[string]any {
	spawnCtx := make([]map[string]any, len(data.SpawnAgents))
	var programIDs []string
	for i, a := range data.SpawnAgents {
		spawnCtx[i] = spawnAgentTemplateVars(a)
		if a.RunsPrograms && !a.SurfaceVariable {
			programIDs = append(programIDs, a.ID)
		}
	}
	excludedCtx := make([]map[string]any, len(excludedDisclosures))
	for i, a := range excludedDisclosures {
		excludedCtx[i] = spawnAgentTemplateVars(a)
	}
	return map[string]any{
		"spawn_agents":         spawnCtx,
		"reach_groups":         reachGroups(data.SpawnAgents),
		"program_agent_ids":    programIDs,
		"excluded_disclosures": excludedCtx,
		"max_in_flight":        data.MaxInFlight,
	}
}

// SpawnRosterRoleVars splits the spawnable roster into read and write worker ids
// so mode partials can name roles from the effective catalog. Surface-variable
// rows are the coordinator itself, not a worker.
func SpawnRosterRoleVars(data SpawnRosterData) map[string]any {
	readIDs := make([]string, 0, len(data.SpawnAgents))
	writeIDs := make([]string, 0, len(data.SpawnAgents))
	for _, a := range data.SpawnAgents {
		if a.SurfaceVariable {
			continue
		}
		if a.CanEdit {
			writeIDs = append(writeIDs, a.ID)
			continue
		}
		readIDs = append(readIDs, a.ID)
	}
	sort.Strings(readIDs)
	sort.Strings(writeIDs)
	return map[string]any{
		"spawn_read_agent_ids":  readIDs,
		"spawn_write_agent_ids": writeIDs,
	}
}

// reachGroups puts the workers that reach the coordinator with the same tools
// in one group, in roster order.
func reachGroups(agents []SpawnAgentView) []map[string]any {
	var groups []map[string]any
	var checkIns [][]CheckIn
	for _, a := range agents {
		if len(a.CheckIns) == 0 {
			continue
		}
		at := slices.IndexFunc(checkIns, func(group []CheckIn) bool { return slices.Equal(group, a.CheckIns) })
		if at < 0 {
			checkIns = append(checkIns, a.CheckIns)
			groups = append(groups, map[string]any{"agent_ids": []string{a.ID}, "check_ins": CheckInVars(a.CheckIns)})
			continue
		}
		groups[at]["agent_ids"] = append(groups[at]["agent_ids"].([]string), a.ID)
	}
	return groups
}

func spawnAgentTemplateVars(a SpawnAgentView) map[string]any {
	return map[string]any{
		"id":               a.ID,
		"name":             a.Name,
		"description":      a.Description,
		"enabled_tools":    a.EnabledTools,
		"denied_tools":     a.DeniedTools,
		"can_edit":         a.CanEdit,
		"can_command":      a.CanCommand,
		"runs_programs":    a.RunsPrograms,
		"downloads":        a.Downloads,
		"clones":           a.Clones,
		"reads_project":    a.ReadsProject,
		"delegates":        a.Delegates,
		"surface_variable": a.SurfaceVariable,
	}
}

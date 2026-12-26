package prompts

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// PreviewTarget binds AuthorRender to an explicit reader state.
type PreviewTarget struct {
	valid     bool
	agentID   string
	surfaceID string
}

// PreviewReader selects an agent/profile and optional coordinator surface for AuthorRender.
func PreviewReader(agentID, surfaceID string) PreviewTarget {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		agentID = CoordinatorProfileID
	}
	return PreviewTarget{
		valid:     true,
		agentID:   agentID,
		surfaceID: strings.TrimSpace(surfaceID),
	}
}

// Valid reports whether the preview target was constructed via PreviewReader.
func (p PreviewTarget) Valid() bool {
	return p.valid
}

// AuthorRenderRequest describes an authored preview.
type AuthorRenderRequest struct {
	ModuleRoot  string         // host configuration root
	ProjectDir  string         // "" = no project overlay
	Reader      PreviewTarget  // explicit preview reader selection
	TemplateRef string         // xor AgentID xor SkillName
	AgentID     string         // renders the full persona through the contract
	SkillName   string         // renders one skill body or resource; AgentID is the reader
	Resource    string         // skill-relative resource path; "" = the SKILL.md body
	SurfaceID   string         // coordinator turn surface for skill renders
	Vars        map[string]any // typed facts merged last into the render context
	Check       bool           // also enforce heading contract + byte budget
}

// AuthorRenderResult carries output and stable violations.
type AuthorRenderResult struct {
	Output     string
	Violations []string
	Revision   string
}

// AuthorRender renders a template or persona preview.
func AuthorRender(ctx context.Context, req AuthorRenderRequest) (AuthorRenderResult, error) {
	moduleRoot := strings.TrimSpace(req.ModuleRoot)
	if moduleRoot == "" {
		return AuthorRenderResult{}, fmt.Errorf("module root required")
	}
	if !req.Reader.Valid() {
		return AuthorRenderResult{}, fmt.Errorf("author render requires an explicit PreviewReader")
	}
	ref := strings.TrimSpace(req.TemplateRef)
	agentID := strings.TrimSpace(req.AgentID)
	if skillName := strings.TrimSpace(req.SkillName); skillName != "" {
		if ref != "" {
			return AuthorRenderResult{}, fmt.Errorf("template ref and --skill are mutually exclusive")
		}
		return renderSkillPreview(ctx, req, skillName, agentID)
	}
	if ref == "" && agentID == "" {
		return AuthorRenderResult{}, fmt.Errorf("a template ref or --agent is required")
	}
	if ref != "" && agentID != "" {
		return AuthorRenderResult{}, fmt.Errorf("template ref and --agent are mutually exclusive")
	}

	engine := NewFileTemplateEngineLayers(PromptLayers{
		ModuleRoot: moduleRoot,
		Site:       SitePromptFilesDir(moduleRoot),
	})
	if project := strings.TrimSpace(req.ProjectDir); project != "" {
		engine = engine.WithProjectOverlays([]string{project})
	}
	engine, err := engine.Snapshot()
	if err != nil {
		return AuthorRenderResult{}, err
	}

	vars := make(map[string]any, len(req.Vars))
	for k, v := range req.Vars {
		vars[k] = v
	}

	out := AuthorRenderResult{Revision: engine.Revision()}
	if agentID != "" {
		reader, err := DeclaredReader(engine.Layers().Catalog, agentID)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		personaEngine, _, ref, data, err := personaVars(ctx, engine, agentID, reader, vars)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		body, err := personaEngine.Render(ctx, ref, data)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		out.Output = body
	} else {
		reader, renderVars, err := resolveTemplatePreviewVars(ctx, engine, req.Reader, vars)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		var body string
		if subRef, ok := strings.CutPrefix(ref, GuidanceTemplatePrefix); ok {
			name := strings.TrimSuffix(subRef, ".md")
			if !IsZeroToolUtilityTemplate(name) {
				body, err = NewGuidanceRenderer(engine).RenderWithReader(ctx, reader, name, renderVars)
			} else {
				body, err = engine.Render(ctx, ref, renderVars)
			}
		} else {
			body, err = engine.Render(ctx, ref, renderVars)
		}
		if err != nil {
			return AuthorRenderResult{}, err
		}
		out.Output = body
	}

	if !req.Check {
		return out, nil
	}
	violations, err := ValidatePersonaRender(agentID, out.Output)
	if err != nil {
		return AuthorRenderResult{}, err
	}
	out.Violations = violations
	return out, nil
}

// renderSkillPreview renders one skill the way skills_read delivers it: project
// skills literal, pack bodies and references/*.md through their template with
// the caller surface vars and pack configuration.
func renderSkillPreview(ctx context.Context, req AuthorRenderRequest, skillName, agentID string) (AuthorRenderResult, error) {
	sk, err := loadRenderSkill(skillName, req.ProjectDir)
	if err != nil {
		return AuthorRenderResult{}, err
	}
	resource := strings.TrimSpace(req.Resource)
	source := sk.Body
	if resource != "" {
		body, err := sk.ReadResource(resource)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		source = string(body)
	}
	if agentID == "" {
		agentID = req.Reader.agentID
	}
	surfID := req.SurfaceID
	if strings.TrimSpace(surfID) == "" {
		surfID = req.Reader.surfaceID
	}
	profileID, surfaceID, err := skillPreviewProfile(agentID, surfID)
	if err != nil {
		return AuthorRenderResult{}, err
	}
	reader, err := skillPreviewReader(profileID, surfaceID)
	if err != nil {
		return AuthorRenderResult{}, err
	}
	out := AuthorRenderResult{}
	templated := !sk.Project && (resource == "" || sk.TemplatesResource(resource))
	var vars map[string]any
	if templated {
		var err error
		vars, err = skillPreviewVars(req.Vars, reader, sk)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		tpl, err := pongoplain.Compile(source)
		if err != nil {
			return AuthorRenderResult{}, fmt.Errorf("skill %q: %w", sk.Name, err)
		}
		rendered, err := pongoplain.Execute(ctx, tpl, vars)
		if err != nil {
			return AuthorRenderResult{}, fmt.Errorf("skill %q: %w", sk.Name, err)
		}
		out.Output = rendered
	} else {
		out.Output = source
	}
	if req.Check {
		held := reader.Held()
		if !reader.CanReachProgram("external") {
			delete(held, toolcontract.ReachCommandExternalExecSelector)
		}
		check, err := checkSkillRender(sk, resource, source, out.Output, templated, held)
		if err != nil {
			return AuthorRenderResult{}, err
		}
		violations := check.Violations
		if templated && !sk.UserProvided {
			extra, err := checkSkillRenderVarVariants(ctx, source, vars, check.Unreachable, held)
			if err != nil {
				return AuthorRenderResult{}, err
			}
			violations = append(violations, extra...)
		}
		out.Violations = violations
	}
	return out, nil
}

// skillPreviewProfile resolves the reader profile and turn surface a skill
// preview renders with: the agent's tool profile, with the routing surface as
// the coordinator default. No agent previews as the coordinator agent.
func skillPreviewProfile(agentID, surfaceID string) (string, string, error) {
	if strings.TrimSpace(agentID) == "" {
		coordinator, err := agentdef.CoordinatorAgent()
		if err != nil {
			return "", "", err
		}
		agentID = coordinator
	}
	profileID, err := ToolProfileForAgent(agentID)
	if err != nil {
		return "", "", err
	}
	surfaceID = strings.TrimSpace(surfaceID)
	if profileID == CoordinatorProfileID && surfaceID == "" {
		surfaceID = spawn.SurfaceImplementRouting
	}
	return profileID, surfaceID, nil
}

func skillPreviewReader(profileID, surfaceID string) (Reader, error) {
	if surfaceID == "" {
		return DeclaredReader(nil, profileID)
	}
	profiles, err := declaredToolProfiles(nil)
	if err != nil {
		return Reader{}, err
	}
	plan, err := CompileSurfacePlan(surfaceID, 1)
	if err != nil {
		return Reader{}, err
	}
	return NewReader(HostFacts{
		Profiles:       profiles,
		RootCount:      1,
		FolderDatabase: true,
		HasGit:         true,
		WebSearch:      true,
	}, TurnProjection{ProfileID: profileID, SurfaceID: surfaceID, Offered: plan.AddressableNames(), Declared: true})
}

// skillPreviewVars builds the render context one pack skill read carries: the
// caller surface vars, the pack's effective configuration, and the explicit
// preview vars on top.
func skillPreviewVars(explicit map[string]any, reader Reader, sk skills.Skill) (map[string]any, error) {
	vars, err := SkillVars(reader)
	if err != nil {
		return nil, err
	}
	configuration, err := packConfigurationVars(sk.PackID)
	if err != nil {
		return nil, err
	}
	if configuration == nil {
		configuration = map[string]any{}
	}
	vars["configuration"] = configuration
	for k, v := range explicit {
		vars[k] = v
	}
	return vars, nil
}

// loadRenderSkill finds one skill in the effective catalog, project skills
// combined over the device catalog the way a session combines them.
func loadRenderSkill(name, projectDir string) (skills.Skill, error) {
	loaded, err := loadRenderSkills(projectDir)
	if err != nil {
		return skills.Skill{}, err
	}
	for _, sk := range loaded {
		if sk.Name == name {
			return sk, nil
		}
	}
	return skills.Skill{}, fmt.Errorf("skill %q not found in the effective catalog", name)
}

func loadRenderSkills(projectDir string) ([]skills.Skill, error) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	device, _ := extpacks.LoadEffectiveSkills(eff)
	if dir := strings.TrimSpace(projectDir); dir != "" {
		project, notes := skills.DiscoverProject([]string{dir})
		loaded, _ := extpacks.CombineSkills(device, nil, project, notes)
		return loaded, nil
	}
	return device, nil
}

// packConfigurationVars resolves one pack's effective configuration values the
// way the runtime's skills_read does, from the active catalog's configuration
// contributions and desired state.
func packConfigurationVars(packID string) (map[string]any, error) {
	packID = strings.TrimSpace(packID)
	if packID == "" {
		return map[string]any{}, nil
	}
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	var inputs []contribution.Input
	for _, id := range eff.LoadedUnitIDs() {
		u, ok := eff.Loaded[id]
		if !ok {
			continue
		}
		kind, ok := contribution.KindForUnitRoot(u.Kind)
		if !ok || kind != contribution.KindConfiguration {
			continue
		}
		origin := ""
		if path, ok := eff.UnitPath(id); ok {
			origin = path.String()
		}
		inputs = append(inputs, contribution.Input{
			UnitID:         id,
			Kind:           kind,
			ProviderPackID: u.WinnerPackID,
			Body:           u.Content,
			Origin:         origin,
		})
	}
	set, err := contribution.Compile(contribution.CompileInput{
		Units:         inputs,
		Configuration: eff.Desired.Configuration,
		UnitProvider: func(id string) (string, bool) {
			_, provider, ok := eff.UnitContent(id)
			return provider, ok
		},
		PackPresent:   eff.PackContributed,
		PackDependsOn: eff.PackDependsOn,
		ProviderRank: func(packID string) contribution.ProviderRank {
			if eff.StockAuthority(packID) {
				return contribution.RankStock
			}
			return contribution.RankDevice
		},
	})
	if err != nil {
		return nil, err
	}
	return set.SettingsForPack(packID), nil
}

// checkSkillRender records the authoring violations a skill preview must fix:
// the byte budget, template markers that leaked outside verbatim protection,
// and tool names the rendered copy tells its reader to call but the target
// profile and surface cannot reach.
func checkSkillRender(sk skills.Skill, resource, source, rendered string, templated bool, reachable map[string]bool) (skillRenderCheck, error) {
	var violations []string
	budget := skills.BundledBodyBudget
	name := sk.Name
	if resource != "" {
		budget = skills.BundledResourceBudget
		name = sk.Name + "/" + resource
	}
	if len(rendered) > budget {
		violations = append(violations, fmt.Sprintf("budget_exceeded:%s:%d/%d", name, len(rendered), budget))
	}
	if !templated {
		return skillRenderCheck{Violations: violations}, nil
	}
	if leftoverTemplateMarkers(source, rendered) {
		violations = append(violations, "leftover_template_markers")
	}
	if sk.UserProvided {
		return skillRenderCheck{Violations: violations}, nil
	}
	declared, err := skillDeclaredNames()
	if err != nil {
		return skillRenderCheck{}, err
	}
	unreachable := skillUnreachableNames(rendered, declared, reachable)
	for _, tool := range unreachable {
		violations = append(violations, "unreachable_tool:"+tool)
	}
	for _, drift := range RenderedProseStructureDrift(rendered) {
		violations = append(violations, "prose_drift:"+drift)
	}
	return skillRenderCheck{Violations: violations, Unreachable: unreachable}, nil
}

// skillRenderCheck is a skill preview's violations, with the unreachable tool
// names its base render reported kept as names.
type skillRenderCheck struct {
	Violations  []string
	Unreachable []string
}

// skillRenderVarOverrides are the environment facts the default skill preview
// never varies: a git-less workspace and workspace root counts other than one.
// Guard branches under these facts hide or show copy per reader state, so
// --check renders each and reports what the branches expose.
var skillRenderVarOverrides = []struct {
	key   string
	value any
}{
	{"has_git", false},
	{"root_count", 0},
	{"root_count", 2},
}

// checkSkillRenderVarVariants renders the skill under the environment states
// the default preview never varies and reports rendered tool mentions those
// branches expose that the reader cannot reach. Each violation names the
// variant that exposed it; names the base render already reports are left to
// the base violation.
func checkSkillRenderVarVariants(ctx context.Context, source string, vars map[string]any, baseUnreachable []string, reachable map[string]bool) ([]string, error) {
	declared, err := skillDeclaredNames()
	if err != nil {
		return nil, err
	}
	reported := map[string]bool{}
	for _, name := range baseUnreachable {
		reported[name] = true
	}
	var violations []string
	seen := map[string]bool{}
	for _, override := range skillRenderVarOverrides {
		variant := make(map[string]any, len(vars)+1)
		for k, v := range vars {
			variant[k] = v
		}
		variant[override.key] = override.value
		tpl, err := pongoplain.Compile(source)
		if err != nil {
			return nil, err
		}
		rendered, err := pongoplain.Execute(ctx, tpl, variant)
		if err != nil {
			return nil, err
		}
		for _, tool := range skillUnreachableNames(rendered, declared, reachable) {
			if reported[tool] || seen[tool] {
				continue
			}
			seen[tool] = true
			violations = append(violations, fmt.Sprintf("unreachable_tool:%s [%s=%v]", tool, override.key, override.value))
		}
	}
	return violations, nil
}

// skillDeclaredNames builds the declared tool vocabulary the unreachable check
// resolves names against.
func skillDeclaredNames() (map[string]bool, error) {
	cfg, err := nativemanifest.Load()
	if err != nil {
		return nil, fmt.Errorf("native tool manifest: %w", err)
	}
	names := map[string]bool{}
	for _, list := range [][]string{cfg.AllTools(), cfg.HostProducedTools, cfg.AllOperations()} {
		for _, name := range list {
			if name = strings.TrimSpace(name); name != "" {
				names[name] = true
			}
		}
	}
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil {
		return nil, err
	}
	for name := range schemas.Tools {
		if name = strings.TrimSpace(name); name != "" {
			names[name] = true
		}
	}
	return names, nil
}

// namedToolCall matches backticked names — how copy tells a reader to call
// something — the same shape toolvocab scans for, including the `tool --flag`
// invocation form audience.go's namedTool recognizes.
var namedToolCall = regexp.MustCompile("`([a-z][a-z0-9_]*)(?:`|[ \t]*\\(|[ \t]+--)")

// skillUnreachableNames returns the declared tools, operations, and command
// forms rendered text names that reachable cannot satisfy, sorted.
func skillUnreachableNames(text string, declared, reachable map[string]bool) []string {
	seen := map[string]bool{}
	for _, m := range namedToolCall.FindAllStringSubmatch(text, -1) {
		name := m[1]
		if !declared[name] {
			continue
		}
		if reachable[name] || toolcontract.CommandLanguageReachable(name, reachable) {
			continue
		}
		seen[name] = true
	}
	for _, name := range toolcontract.HyphenatedCommandFormsIn(text) {
		if reachable[name] || toolcontract.CommandLanguageReachable(name, reachable) {
			continue
		}
		seen[name] = true
	}
	if !reachable[toolcontract.ReachCommandMutation] {
		for _, name := range commandmode.MutatingMixedModeInvocationsIn(text) {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// verbatimBlock matches the verbatim protection a template wraps literal
// marker text in.
var verbatimBlock = regexp.MustCompile(`(?s)\{% verbatim %\}(.*?)\{% endverbatim %\}`)

// leftoverTemplateMarkers reports markers that survived rendering outside
// verbatim protection: verbatim contents are preserved literally, so they are
// stripped from the output before the scan.
func leftoverTemplateMarkers(source, rendered string) bool {
	for _, match := range verbatimBlock.FindAllStringSubmatch(source, -1) {
		rendered = strings.ReplaceAll(rendered, match[1], "")
	}
	return strings.Contains(rendered, "{{") || strings.Contains(rendered, "{%")
}

// resolveTemplatePreviewVars constructs the preview Reader (applying any CLI
// --var capability overrides through NewReader) and renders matching unit slots.
func resolveTemplatePreviewVars(ctx context.Context, engine *FileTemplateEngine, target PreviewTarget, vars map[string]any) (Reader, map[string]any, error) {
	reader, err := resolveTemplatePreviewReader(engine.Layers().Catalog, target, vars)
	if err != nil {
		return Reader{}, nil, err
	}
	occurrence := make(map[string]any, len(vars))
	for k, v := range vars {
		if !IsDeclaredOrReservedReaderFact(k) {
			occurrence[k] = v
		}
	}
	renderVars, err := Vars(reader, occurrence)
	if err != nil {
		return Reader{}, nil, err
	}
	if _, ok := renderVars["units"]; !ok {
		catalog, err := UnitCatalogForEngine(engine)
		if err != nil {
			return Reader{}, nil, fmt.Errorf("unit catalog: %w", err)
		}
		sel := reader.Selection()
		if mode, _ := vars["execution_mode"].(string); strings.TrimSpace(mode) != "" {
			sel.Mode = strings.TrimSpace(mode)
		}
		if canRequest, ok := vars["profile_can_request"].(map[string]bool); ok {
			tools := maps.Clone(sel.Held)
			for name, ok := range canRequest {
				if ok {
					tools[name] = true
				}
			}
			var classes []toolcontract.CommandEffectClass
			if renderVars["profile_command_mutation"] == true {
				classes = append(classes, toolcontract.CommandMutation)
			}
			if renderVars["profile_command_external_exec"] == true {
				classes = append(classes, toolcontract.CommandExternalExec)
			}
			if renderVars["profile_command_network_egress"] == true {
				classes = append(classes, toolcontract.CommandNetworkEgress)
			}
			effects, _ := toolcontract.NewCommandEffects(classes...)
			sel.Held = readerProfileHeldSet(sandbox.ToolProfile{}, tools, sandbox.CommandAuthority{Effects: effects}, renderVars["command_external_hidden"] == true)
		}
		blocks, err := RenderUnitSlots(ctx, UnitRendererFor(engine), catalog, sel, renderVars)
		if err != nil {
			return Reader{}, nil, err
		}
		MergeUnitVars(renderVars, blocks)
	}
	return reader, renderVars, nil
}

func resolveTemplatePreviewReader(eff *extpacks.EffectiveCatalog, target PreviewTarget, vars map[string]any) (Reader, error) {
	profiles, err := declaredToolProfiles(eff)
	if err != nil {
		return Reader{}, err
	}
	profileID := strings.TrimSpace(target.agentID)
	if profileID == "" {
		profileID = CoordinatorProfileID
	}
	if !hasProfileID(profiles, profileID) {
		resolved, err := ToolProfileForAgent(profileID)
		if err != nil {
			return Reader{}, err
		}
		profileID = resolved
	}
	hasToolOverrides := false
	_, hasOfferedList := vars["offered_tools"]
	_, hasCmdMut := vars["profile_command_mutation"]
	_, hasCmdExt := vars["profile_command_external_exec"]
	_, hasCmdNet := vars["profile_command_network_egress"]
	_, hasCmdHidden := vars["command_external_hidden"]
	for key := range vars {
		if strings.HasPrefix(key, "profile_has_") {
			hasToolOverrides = true
			break
		}
	}
	if !hasToolOverrides && !hasOfferedList && !hasCmdMut && !hasCmdExt && !hasCmdNet && !hasCmdHidden {
		if target.surfaceID != "" {
			return skillPreviewReader(profileID, target.surfaceID)
		}
		return DeclaredReader(eff, profileID)
	}

	var base Reader
	if target.surfaceID != "" {
		base, err = skillPreviewReader(profileID, target.surfaceID)
	} else {
		base, err = DeclaredReader(eff, profileID)
	}
	if err != nil {
		return Reader{}, err
	}
	visibleSet := map[string]bool{}
	if hasOfferedList {
		switch raw := vars["offered_tools"].(type) {
		case []string:
			for _, name := range raw {
				if name = strings.TrimSpace(name); name != "" {
					visibleSet[name] = true
				}
			}
		case []any:
			for _, elem := range raw {
				if name, ok := elem.(string); ok && strings.TrimSpace(name) != "" {
					visibleSet[strings.TrimSpace(name)] = true
				}
			}
		}
	} else {
		for _, name := range base.Offered() {
			visibleSet[name] = true
		}
	}
	for key, val := range vars {
		if name, ok := strings.CutPrefix(key, "profile_has_"); ok && name != "" {
			if b, isBool := val.(bool); isBool {
				if b {
					visibleSet[name] = true
				} else {
					delete(visibleSet, name)
				}
			}
		}
	}
	adjusted := make([]sandbox.ToolProfile, len(profiles))
	copy(adjusted, profiles)
	if hasCmdMut || hasCmdExt || hasCmdNet {
		var classes []toolcontract.CommandEffectClass
		if vars["profile_command_mutation"] == true {
			classes = append(classes, toolcontract.CommandMutation)
			visibleSet["command"] = true
		}
		if vars["profile_command_external_exec"] == true {
			classes = append(classes, toolcontract.CommandExternalExec)
			visibleSet["command"] = true
		}
		if vars["profile_command_network_egress"] == true {
			classes = append(classes, toolcontract.CommandNetworkEgress)
			visibleSet["command"] = true
		}
		effects, _ := toolcontract.NewCommandEffects(classes...)
		for i := range adjusted {
			if adjusted[i].ID == profileID {
				adjusted[i].CommandEffects = effects
			}
		}
	}
	visible := make([]string, 0, len(visibleSet))
	for name := range visibleSet {
		visible = append(visible, name)
	}
	sort.Strings(visible)
	return NewReader(HostFacts{
		Profiles:              adjusted,
		RootCount:             1,
		FolderDatabase:        true,
		HasGit:                true,
		WebSearch:             true,
		CommandExternalHidden: vars["command_external_hidden"] == true,
	}, TurnProjection{ProfileID: profileID, SurfaceID: target.surfaceID, Offered: visible, Declared: true})
}

// ValidatePersonaRender checks the final composed persona, not source fragments.
func ValidatePersonaRender(agentID, body string) ([]string, error) {
	violations, err := validatePersonaContractRender(agentID, body)
	if err != nil {
		return nil, err
	}
	budgets, err := LoadPromptBudgets()
	if err != nil {
		return nil, fmt.Errorf("prompt budgets: %w", err)
	}
	if capBytes := budgets.Sizes.Cap("worker_personas", agentID); len(body) > capBytes {
		violations = append(violations, fmt.Sprintf("budget_exceeded:%s:%d/%d", agentID, len(body), capBytes))
	}
	return violations, nil
}

// validatePersonaContractRender enforces invariants required for a worker to
// run. Per-artifact byte caps stay in ValidatePersonaRender for authoring and
// release checks because runtime render variables can add legitimate content.
func validatePersonaContractRender(agentID, body string) ([]string, error) {
	if agentID == "" {
		return nil, nil
	}
	contract, err := LoadPersonaContract()
	if err != nil {
		return nil, fmt.Errorf("persona contract: %w", err)
	}
	var violations []string
	for _, heading := range contract.RequiredHeadingsRendered {
		heading = strings.TrimSpace(heading)
		if heading == "" {
			continue
		}
		if !strings.Contains(body, heading) {
			violations = append(violations, "missing_heading:"+heading)
		}
	}
	if def, ok := contract.Agents[agentID]; ok {
		for _, entry := range def.MustSubstringsRendered {
			must := strings.TrimSpace(entry.Text)
			if must != "" && !strings.Contains(body, must) {
				violations = append(violations, "missing_substring:"+must)
			}
		}
	}
	return violations, nil
}

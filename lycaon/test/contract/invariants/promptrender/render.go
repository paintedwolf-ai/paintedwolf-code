// Package promptrender renders the stock prompts across the Cartesian hoststate
// matrix and holds the invariants over what renders: every persona, template,
// unit, procedure, kick, inject, and skill renders, fits its budget, keeps its
// prose intact, covers both branch outcomes, and names only what its reader can reach.
package promptrender

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/flosch/pongo2/v6"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// Stock is the stock catalog with the tool profiles and tool vocabulary a
// render reads.
type Stock struct {
	Catalog  *extpacks.EffectiveCatalog
	Profiles []sandbox.ToolProfile
	Schemas  *toolschema.Config
	Names    *toolvocab.Catalog
	Prunable *toolvocabtest.PrunableSchemaIndex
	Vocab    *toolvocabtest.BacktickVocab
	// Site is the checkout's distribution prompt overlay, which a render
	// reads before the bundled templates.
	Site string
}

// Engine renders the stock templates under the checkout's site overlay.
func (s *Stock) Engine() *prompts.FileTemplateEngine {
	return templateEngine(s.Site, s.Catalog)
}

// templateEngine renders catalog under site. Without overlay files the engine
// is a snapshot, whose revision lets renders reuse a compiled template instead
// of compiling it for every render.
func templateEngine(site string, catalog *extpacks.EffectiveCatalog) *prompts.FileTemplateEngine {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot: configlayout.FindModuleRoot(),
		Site:       site,
		Catalog:    catalog,
	})
	if hasSiteOverlayFiles(site) {
		return engine
	}
	if snapshot, err := engine.Snapshot(); err == nil {
		return snapshot
	}
	return engine
}

// LoadStock resolves the stock catalog with no device choices.
func LoadStock(ctx context.Context) (*Stock, error) {
	if anchor.DefaultRegistry() == nil {
		if reg, regErr := anchor.LoadRegistryFromConfigRoot(); regErr == nil {
			anchor.SetDefaultRegistry(reg)
		}
	}
	content, err := extpacks.DiscoverStockContent()
	if err != nil {
		return nil, err
	}
	eff := extpacks.Resolve(ctx, extpacks.ResolveInput{Packs: content, Desired: extpacks.EmptyDesired()})
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	if err != nil {
		return nil, fmt.Errorf("load tool profiles: %w", err)
	}
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil {
		return nil, fmt.Errorf("load tool schemas: %w", err)
	}
	names, err := toolvocab.NewCatalog(schemas, profiles, toolvocab.Provenance{})
	if err != nil {
		return nil, err
	}
	prunable, err := toolvocabtest.StockPrunableSchemaIndex()
	if err != nil {
		return nil, fmt.Errorf("load prunable schema index: %w", err)
	}
	vocab, err := toolvocabtest.StockBacktickVocab()
	if err != nil {
		return nil, fmt.Errorf("load backtick vocab: %w", err)
	}
	return &Stock{
		Catalog:  eff,
		Profiles: profiles,
		Schemas:  schemas,
		Names:    names,
		Prunable: prunable,
		Vocab:    vocab,
	}, nil
}

// PersonaEngine renders personas and agent templates from the module.
func PersonaEngine() *prompts.FileTemplateEngine {
	return prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
}

// Text is one rendered text.
type Text struct {
	Label    string
	Text     string
	Resource bool
}

// SkillRender is one stock skill rendered for one reader authority.
type SkillRender struct {
	Skill     skills.Skill
	Reader    string
	State     prompts.Reader
	Authority hoststate.TurnAuthority
	Parts     []Text
}

// SkillText is one stock skill's rendered text for one reader, without the
// reader's authority.
type SkillText struct {
	Skill  skills.Skill
	Reader string
	Parts  []Text
}

func skillTexts(renders []SkillRender) []SkillText {
	out := make([]SkillText, len(renders))
	for i, sr := range renders {
		out[i] = SkillText{Skill: sr.Skill, Reader: sr.Reader, Parts: sr.Parts}
	}
	return out
}

// SkillSurfaceAudit summarizes skill discovery, preload, exclusion, and schema-narrowing checks.
type SkillSurfaceAudit struct {
	Renders                        []SkillRender
	AllStockSkillNames             []string
	StockDeliveredSkills           map[string]bool
	StockImplementSkills           map[string]bool
	DeferredCommandImplementSkills map[string]bool
	AdmittedChecks                 int
	ExcludedChecks                 int
	DiscoveryChecks                int
	PreloadProcedureChecks         int
	PreloadPointerChecks           int
	ToolEventChecks                int
	WarmColdNarrowingChecks        int
	Violations                     []string
}

// RenderStockSkills renders every stock skill across hoststate coordinator and
// worker states (floor_only, partly_loaded, all_loaded, all 4 postures,
// Agent/Ask, WebSearch on/off, mixed 2-root Git orders, external hidden, temp
// states, and pack overlays), deduplicating identical var-map renders while
// retaining every distinct authority projection.
func RenderStockSkills(stock *Stock) ([]SkillRender, error) {
	audit, err := AuditStockSkillSurfaces(context.Background(), stock, hoststate.NewRenderCache())
	if err != nil {
		return nil, err
	}
	if len(audit.Violations) > 0 {
		return nil, fmt.Errorf("skill surface audit violations:\n%s", strings.Join(audit.Violations, "\n"))
	}
	return audit.Renders, nil
}

var cachedStockSkillAudit = sync.OnceValues(func() (SkillSurfaceAudit, error) {
	ctx := context.Background()
	s, err := LoadStock(ctx)
	if err != nil {
		return SkillSurfaceAudit{}, err
	}
	return auditStockSkillSurfacesUncached(ctx, s, hoststate.NewRenderCache())
})

// AuditStockSkillSurfaces evaluates skill admission, exclusion, discovery
// listings, preloads, warm/cold projected-schema narrowing, and body/resource
// renders across CoordinatorStates, WorkerStates and the editor turns.
func AuditStockSkillSurfaces(ctx context.Context, stock *Stock, cache *hoststate.RenderCache) (SkillSurfaceAudit, error) {
	if stock != nil && !hasSiteOverlayFiles(stock.Site) && pongoplain.ActiveBranchRecorder.Load() == nil {
		if defaultStock, err := LoadStock(ctx); err == nil && defaultStock.Catalog.Revision == stock.Catalog.Revision {
			return cachedStockSkillAudit()
		}
	}
	return auditStockSkillSurfacesUncached(ctx, stock, cache)
}

func auditStockSkillSurfacesUncached(ctx context.Context, stock *Stock, cache *hoststate.RenderCache) (SkillSurfaceAudit, error) {
	defer holdRecipients()()
	var audit SkillSurfaceAudit
	loaded, err := StockSkills(stock)
	if err != nil {
		return audit, err
	}
	if cache == nil {
		cache = hoststate.NewRenderCache()
	}

	injRenderer := prompts.NewInjectRenderer(stock.Engine())
	seenRenderAuth := map[string]bool{}
	seenReaderFP := map[string]bool{}
	seenPreloadFP := map[string]bool{}
	unconditionalSkills := map[string]bool{}
	emptyReader, err := toolvocabtest.ReaderHolding(nil)
	if err != nil {
		return SkillSurfaceAudit{}, err
	}
	for _, sk := range loaded {
		if !sk.Project && toolvocab.SkillToolsOfferedForReader(sk, emptyReader) {
			unconditionalSkills[sk.Name] = true
		}
	}

	audit.StockDeliveredSkills = map[string]bool{}
	audit.StockImplementSkills = map[string]bool{}
	audit.DeferredCommandImplementSkills = map[string]bool{}
	for _, sk := range loaded {
		if !sk.Project {
			audit.AllStockSkillNames = append(audit.AllStockSkillNames, sk.Name)
		}
	}
	slices.Sort(audit.AllStockSkillNames)

	processState := func(label, overlayID, catalogRev, profileID string, profiles []sandbox.ToolProfile, sessionMode api.SessionMode, posture api.SessionPosture, auth hoststate.TurnAuthority, effectiveSkills []skills.Skill, recordImplement bool) error {
		activeSkills := loaded
		if effectiveSkills != nil {
			activeSkills = effectiveSkills
		}
		fp := auth.Digest + "|" + auth.Reader.Fingerprint() + "|" + string(sessionMode) + "|" + string(posture) + "|" + profileID + "|" + catalogRev
		if seenReaderFP[fp] {
			return nil
		}
		seenReaderFP[fp] = true

		hasProcExec := profileHasProcessExecSurface(profiles, profileID, sessionMode, posture)
		vars, vErr := prompts.SkillVars(auth.Reader)
		if vErr != nil {
			return vErr
		}
		varsWithCfg := make(map[string]any, len(vars)+1)
		for k, v := range vars {
			varsWithCfg[k] = v
		}
		varsWithCfg["configuration"] = map[string]any{}

		var admitted []skills.Skill
		renderedBody := make(map[string]string, len(activeSkills))
		for _, sk := range activeSkills {
			if sk.Project {
				continue
			}
			if strings.TrimSpace(sk.Metadata["host_resources"]) != "" && !hasProcExec {
				audit.ExcludedChecks++
				continue
			}
			if !toolvocab.SkillToolsOfferedForReader(sk, auth.Reader) {
				audit.ExcludedChecks++
				if unconditionalSkills[sk.Name] {
					audit.Violations = append(audit.Violations, fmt.Sprintf("%s excluded unconditional skill %s", label, sk.Name))
				}
				continue
			}
			audit.AdmittedChecks++
			admitted = append(admitted, sk)
			if overlayID == "stock" {
				audit.StockDeliveredSkills[sk.Name] = true
				if recordImplement && !slices.Equal(sk.AnyOfTools(), []string{"command"}) {
					audit.StockImplementSkills[sk.Name] = true
				}
			}
			if overlayID == "own-implement-full-deferred-command" && profileID == "implement" {
				audit.DeferredCommandImplementSkills[sk.Name] = true
			}

			parts, rErr := renderSkillCachedWithDigest(ctx, cache, catalogRev, sk, varsWithCfg)
			if rErr != nil {
				return rErr
			}
			if len(parts) > 0 {
				renderedBody[sk.Name] = parts[0].Text
			}
			pairKey := fmt.Sprintf("%s\x00%s\x00%s\x00%v/%v/%v/%v/%v/%v/%v/%v/%v/%v",
				catalogRev, sk.Name, auth.Digest, vars["can_git_read"], vars["can_any_git_read"], vars["can_git_commit"],
				vars["has_git"], vars["has_any_git_root"], vars["root_count"], vars["can_ask_user_secret"],
				vars["session_scratch_dir"], vars["on_worker_branch"], vars["worker_leg"])
			if !seenRenderAuth[pairKey] {
				seenRenderAuth[pairKey] = true
				audit.Renders = append(audit.Renders, SkillRender{
					Skill:     sk,
					Reader:    label,
					State:     auth.Reader,
					Authority: auth,
					Parts:     parts,
				})
			}
		}

		preloadKey := profileID + "|" + auth.Digest + "|" + auth.Reader.Fingerprint() + "|" + catalogRev + "|" + skillNamesKey(admitted)
		checkInjections := !seenPreloadFP[preloadKey]
		if checkInjections {
			seenPreloadFP[preloadKey] = true
		}
		verifySkillDiscoveryAndPreloads(ctx, injRenderer, label, profileID, auth, admitted, renderedBody, checkInjections, &audit)
		return nil
	}

	coordPairs, err := cachedCoordinatorPairs()
	if err != nil {
		return audit, err
	}
	overlaySkillsCache := map[string][]skills.Skill{}
	effectiveSkillsOf := func(overlay hoststate.PackOverlay) ([]skills.Skill, string, error) {
		if overlay.Catalog == nil || overlay.ID == "stock" {
			return nil, stock.Catalog.Revision, nil
		}
		rev := overlay.Catalog.Revision
		if rev == "" {
			rev = "overlay:" + overlay.ID
		}
		if cached, found := overlaySkillsCache[overlay.ID]; found {
			return cached, rev, nil
		}
		cached, diags := extpacks.LoadEffectiveSkills(overlay.Catalog)
		if extpacks.HasErrorDiagnostic(diags) {
			return nil, "", fmt.Errorf("load skills for overlay %s: %+v", overlay.ID, diags)
		}
		if cached == nil {
			cached = []skills.Skill{}
		}
		overlaySkillsCache[overlay.ID] = cached
		return cached, rev, nil
	}
	for _, cp := range coordPairs {
		st := cp.state
		overlaySkills, catalogRev, err := effectiveSkillsOf(st.Overlay)
		if err != nil {
			return audit, err
		}
		if err := processState(st.ID, st.PackOverlayID, catalogRev, prompts.CoordinatorProfileID, overlayProfiles(stock, st.Overlay), st.SessionMode, st.Posture, cp.auth, overlaySkills, false); err != nil {
			return audit, err
		}
	}

	workerPairs, err := cachedWorkerPairs()
	if err != nil {
		return audit, err
	}
	editors, err := editorTurnReps(ctx, workerPairs)
	if err != nil {
		return audit, err
	}
	for _, e := range editors {
		if err := processState(e.ws.ID, "stock", stock.Catalog.Revision, e.ws.ToolProfile, stock.Profiles, e.ws.ParentSessionMode, e.ws.Posture, e.auth, nil, false); err != nil {
			return audit, err
		}
	}
	for _, wp := range workerPairs {
		overlaySkills, catalogRev, err := effectiveSkillsOf(wp.ws.Overlay)
		if err != nil {
			return audit, err
		}
		overlayID := wp.ws.Overlay.ID
		recImpl := overlayID == "stock" && wp.ws.ToolProfile == "implement" &&
			wp.ws.Loading == hoststate.WorkerLoadingStickyOnly &&
			wp.ws.Posture == api.SessionPostureBuild && wp.ws.ParentSessionMode == api.SessionModeAgent &&
			wp.ws.RootCount == 1 && wp.ws.HasGit && !wp.ws.CommandExternalHidden
		if err := processState(wp.ws.ID, overlayID, catalogRev, wp.ws.ToolProfile, overlayProfiles(stock, wp.ws.Overlay), wp.ws.ParentSessionMode, wp.ws.Posture, wp.auth, overlaySkills, recImpl); err != nil {
			return audit, err
		}
	}

	boundaryAuths, err := skillBoundaryAuthorities(stock, coordPairs, loaded)
	if err != nil {
		return audit, err
	}
	for _, sb := range boundaryAuths {
		rev := stock.Catalog.Revision
		if sb.onlySkills != nil {
			rev = boundarySkillsRevision(stock.Catalog.Revision, sb.onlySkills)
		}
		if err := processState(sb.label, "", rev, sb.profileID, stock.Profiles, sb.mode, sb.posture, sb.auth, sb.onlySkills, false); err != nil {
			return audit, err
		}
	}

	if err := verifyWarmColdSkillSchemaNarrowing(stock, loaded, &audit); err != nil {
		return audit, err
	}
	if audit.PreloadProcedureChecks > 0 && audit.ToolEventChecks == 0 {
		audit.Violations = append(audit.Violations, "skill injection audit never exercised tool-event lifecycle steps")
	}
	return audit, nil
}

// overlayProfiles is the tool profiles the recipient's catalog loads.
func overlayProfiles(stock *Stock, overlay hoststate.PackOverlay) []sandbox.ToolProfile {
	if overlay.Catalog == nil {
		return stock.Profiles
	}
	return overlay.Profiles
}

type compiledSkillUnit struct {
	tpl   *pongo2.Template
	roots []string
}

type cachedSkillResource struct {
	rel  string
	text string
}

var (
	compiledSkillTplCache sync.Map
	skillResourcesCache   sync.Map
)

func compileSkillTemplateCached(unitID, text string) (compiledSkillUnit, error) {
	cKey := unitID + "\x00" + pongoplain.InlineTemplateID(text)
	if v, ok := compiledSkillTplCache.Load(cKey); ok {
		return v.(compiledSkillUnit), nil
	}
	tpl, err := pongoplain.Compile(text)
	if err != nil {
		return compiledSkillUnit{}, err
	}
	rootSet := map[string]bool{}
	for _, sel := range pongoplain.VariableReferences(text) {
		if root := selectorRoot(sel); root != "" {
			rootSet[root] = true
		}
	}
	for _, name := range alwaysKeyedInputs {
		rootSet[name] = true
	}
	roots := make([]string, 0, len(rootSet))
	for name := range rootSet {
		roots = append(roots, name)
	}
	slices.Sort(roots)
	entry := compiledSkillUnit{tpl: tpl, roots: roots}
	compiledSkillTplCache.Store(cKey, entry)
	return entry, nil
}

func skillMarkdownResourcesCached(catalogRev string, sk skills.Skill) ([]cachedSkillResource, error) {
	key := catalogRev + "\x00" + sk.Name + "\x00" + sk.PackID + "\x00" + sk.UnitID + "\x00" + sk.Dir
	if v, ok := skillResourcesCache.Load(key); ok {
		return v.([]cachedSkillResource), nil
	}
	rels, walkErr := sk.MarkdownResources()
	if walkErr != nil {
		return nil, walkErr
	}
	out := make([]cachedSkillResource, 0, len(rels))
	for _, rel := range rels {
		raw, err := sk.ReadResource(rel)
		if err != nil {
			return nil, fmt.Errorf("read %s/%s: %w", sk.Name, rel, err)
		}
		out = append(out, cachedSkillResource{rel: rel, text: string(raw)})
	}
	skillResourcesCache.Store(key, out)
	return out, nil
}

func projectSkillUnitVars(full map[string]any, roots []string) map[string]any {
	out := make(map[string]any, len(roots))
	for _, name := range roots {
		if v, ok := full[name]; ok {
			out[name] = v
		}
	}
	return out
}

func renderSkillCached(
	ctx context.Context,
	cache *hoststate.RenderCache,
	catalogRev string,
	sk skills.Skill,
	vars map[string]any,
) ([]Text, error) {
	data := make(map[string]any, len(vars)+1)
	for name, value := range vars {
		data[name] = value
	}
	data["configuration"] = map[string]any{}
	return renderSkillCachedWithDigest(ctx, cache, catalogRev, sk, data)
}

func renderSkillCachedWithDigest(
	ctx context.Context,
	cache *hoststate.RenderCache,
	catalogRev string,
	sk skills.Skill,
	data map[string]any,
) ([]Text, error) {
	renderOne := func(text, unitID string, resource bool) (Text, error) {
		unit, cErr := compileSkillTemplateCached(unitID, text)
		if cErr != nil {
			return Text{}, fmt.Errorf("compile %s: %w", unitID, cErr)
		}
		key := renderCacheKeyForVars("skill:"+unitID, catalogRev, nil, projectSkillUnitVars(data, unit.roots))
		out, _, err := cache.RenderOrReuse(key, func() (string, error) {
			rOut, eErr := pongoplain.Execute(ctx, unit.tpl, data)
			if eErr != nil {
				return "", fmt.Errorf("render %s: %w", unitID, eErr)
			}
			return rOut, nil
		})
		if err != nil {
			return Text{}, err
		}
		return Text{Label: unitID, Text: out, Resource: resource}, nil
	}

	body, err := renderOne(sk.Body, sk.Name, false)
	if err != nil {
		return nil, err
	}
	resources, err := skillMarkdownResourcesCached(catalogRev, sk)
	if err != nil {
		return nil, err
	}
	parts := make([]Text, 0, 1+len(resources))
	parts = append(parts, body)
	for _, res := range resources {
		part, pErr := renderOne(res.text, sk.Name+"/"+res.rel, true)
		if pErr != nil {
			return nil, pErr
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func verifySkillDiscoveryAndPreloads(
	ctx context.Context,
	injRenderer *prompts.InjectRenderer,
	label, profileID string,
	auth hoststate.TurnAuthority,
	admitted []skills.Skill,
	renderedBody map[string]string,
	checkInjections bool,
	audit *SkillSurfaceAudit,
) {
	surface := prompts.AgentPromptSurface{FullCatalog: true}
	admittedSet := make(map[string]bool, len(admitted))
	for _, sk := range admitted {
		admittedSet[sk.Name] = true
		surface.Skills = append(surface.Skills, prompts.AgentSkillView{
			Name:        sk.Name,
			Description: strings.TrimSpace(sk.Description),
		})
	}
	occ := prompts.AgentPromptSurfaceTemplateVars(surface)
	merged, err := prompts.Vars(auth.Reader, occ)
	if err != nil {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s skill discovery vars: %v", label, err))
		return
	}
	audit.DiscoveryChecks++
	hasSkillsRead := slices.Contains(auth.Offered, "skills_read")
	rows, _ := merged["agent_skills"].([]map[string]any)
	if !hasSkillsRead && len(rows) > 0 {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s retained agent_skills listing without skills_read", label))
	}
	if hasSkillsRead && len(rows) != len(admitted) {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s discovery listing has %d skills, want %d", label, len(rows), len(admitted)))
	}
	for _, row := range rows {
		name, _ := row["name"].(string)
		if !admittedSet[name] {
			audit.Violations = append(audit.Violations, fmt.Sprintf("%s discovery listing includes excluded or repeated skill %q", label, name))
		}
		delete(admittedSet, name)
	}
	if hasSkillsRead && len(admittedSet) > 0 {
		audit.Violations = append(audit.Violations, fmt.Sprintf("%s discovery listing omitted admitted skills %v", label, sortedKeys(admittedSet)))
	}

	if len(admitted) == 0 || !checkInjections {
		return
	}
	verifySkillInjections(label, auth, admitted, audit)
	instrumentSkillGuidanceBranches(ctx, injRenderer, label, profileID, auth, admitted, renderedBody, audit)
}

// StockSkills loads the stock pack skills with their bundled resources; a
// skill diagnostic fails the load.
func StockSkills(stock *Stock) ([]skills.Skill, error) {
	loaded, diags := extpacks.LoadEffectiveSkills(stock.Catalog)
	if len(diags) > 0 {
		messages := make([]string, 0, len(diags))
		for _, diag := range diags {
			messages = append(messages, diag.UnitID+": "+diag.Message)
		}
		return nil, fmt.Errorf("stock skills carry diagnostics:\n%s", strings.Join(messages, "\n"))
	}
	if len(loaded) == 0 {
		return nil, fmt.Errorf("no stock skills loaded")
	}
	return loaded, nil
}

// RenderSkill renders a skill body and each bundled markdown resource the way
// a read delivers them, with the empty configuration map production keeps
// for packs without settings.
func RenderSkill(ctx context.Context, sk skills.Skill, vars map[string]any) ([]Text, error) {
	return renderSkillCached(ctx, hoststate.NewRenderCache(), "", sk, vars)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

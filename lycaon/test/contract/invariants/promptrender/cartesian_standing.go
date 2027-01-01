package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type overlayEngineBundle struct {
	engine  *prompts.FileTemplateEngine
	inj     *prompts.InjectRenderer
	unitCat promptunit.Catalog
}

func runCoordinatorPromptAndProcedureMatrix(
	ctx context.Context,
	s *Stock,
	states []hoststate.CoordinatorState,
	cache *hoststate.RenderCache,
	sum *CartesianSummary,
) error {
	skillsList, err := StockSkills(s)
	if err != nil {
		return err
	}
	resolver, err := newNamedWorkerResolver(ctx, s)
	if err != nil {
		return err
	}
	checkedToolDescAuth := map[string]bool{}
	runStateAuthChecked := map[string]bool{}
	driftChecked := map[string]bool{}
	bundles := map[string]overlayEngineBundle{}
	pairs, err := cachedCoordinatorPairs()
	if err != nil {
		return err
	}

	for idx, cp := range pairs {
		st, auth := cp.state, cp.auth
		sum.markCase("coordinator:" + st.ID)
		if st.PackOverlayID == "stock" {
			checkPythonFloor("coordinator:"+st.ID, auth, sum)
		}
		if st.SessionMode == api.SessionModeAgent && st.RootCount == 0 && st.WorkflowState == hoststate.WorkflowWorkersInFlight {
			if st.TurnProfile.SurfaceID != "implement_park" || auth.Reader.Held()["pack_board"] || auth.Reader.Held()["command"] {
				sum.Violations = append(sum.Violations, fmt.Sprintf("0-root WorkflowWorkersInFlight resolved to surface=%q pack_board=%t command=%t", st.TurnProfile.SurfaceID, auth.Reader.Held()["pack_board"], auth.Reader.Held()["command"]))
			} else {
				sum.FolderlessParkVerified = true
			}
		}

		bKey := engineRev(s, st.Overlay) + ":" + s.Site
		bundle, ok := bundles[bKey]
		if !ok {
			eng := engineForOverlay(s, st.Overlay)
			uc, uErr := prompts.UnitCatalogForEngine(eng)
			if uErr != nil {
				return uErr
			}
			bundle = overlayEngineBundle{
				engine:  eng,
				inj:     prompts.NewInjectRenderer(eng),
				unitCat: uc,
			}
			bundles[bKey] = bundle
		}
		if err := observeTaughtPrograms(ctx, bundle.engine, "coordinator:"+st.ID, bKey, st.SessionMode, auth, cache, sum); err != nil {
			return err
		}
		resolveNamed := resolver.forCoordinatorState(st)
		stSkills, sErr := overlaySkills(s, st.Overlay)
		if sErr != nil {
			return sErr
		}

		if err := renderAndCheckCoordinatorStandingPrompt(ctx, s, bundle.engine, bundle.unitCat, st, auth, stSkills, idx, resolveNamed, cache, sum); err != nil {
			return err
		}
		if driftKey := auth.Digest + "|" + st.TurnProfile.SurfaceID + "|" + bKey; !driftChecked[driftKey] {
			driftChecked[driftKey] = true
			drift, dErr := standingDrift(st, func(v hoststate.CoordinatorState) (string, error) {
				text, _, _, rErr := renderCoordinatorStanding(ctx, s, bundle.engine, bundle.unitCat, v, auth, stSkills, idx, cache)
				return text, rErr
			})
			if dErr != nil {
				return dErr
			}
			sum.Violations = append(sum.Violations, drift...)
		}
		if err := renderRunStateVariants(ctx, s, bundle, st, auth, stSkills, idx, resolveNamed, cache, runStateAuthChecked, sum); err != nil {
			return err
		}
		if err := renderAndCheckToolProcedures(ctx, s, bundle.inj, "coord:"+st.ID, st.Overlay.Catalog.Revision, &st, auth, st.SessionMode, st.Posture, resolveNamed, cache, sum); err != nil {
			return err
		}
		if !checkedToolDescAuth[auth.Digest] {
			checkedToolDescAuth[auth.Digest] = true
			checkProjectedToolDescriptions(s, st.ID, auth, st.SessionMode, st.Posture, resolveNamed, sum)
		}
	}

	// Exercise mode-transition shell and host-resources / multi-root truncation boundary renders.
	return runCoordinatorStandingBoundaryVariants(ctx, s, states, skillsList, resolver, sum)
}

func engineForOverlay(s *Stock, overlay hoststate.PackOverlay) *prompts.FileTemplateEngine {
	cat := s.Catalog
	if overlay.Catalog != nil {
		cat = overlay.Catalog
	}
	return templateEngine(s.Site, cat)
}

func renderAndCheckCoordinatorStandingPrompt(
	ctx context.Context,
	s *Stock,
	engine *prompts.FileTemplateEngine,
	unitCat promptunit.Catalog,
	st hoststate.CoordinatorState,
	auth hoststate.TurnAuthority,
	skillsList []skills.Skill,
	variantIdx int,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	cache *hoststate.RenderCache,
	sum *CartesianSummary,
) error {
	promptText, rKey, vars, err := renderCoordinatorStanding(ctx, s, engine, unitCat, st, auth, skillsList, variantIdx, cache)
	if err != nil {
		return err
	}
	sum.CoordinatorPromptCount++
	label := fmt.Sprintf("coordinator standing %s (%s)", st.TurnProfile.SurfaceID, st.ID)
	if msg := checkDirectWorkReturnsInput(st.DirectWorkReturns, label, vars); msg != "" {
		sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, msg)
	}
	sum.Violations = append(sum.Violations, checkEditGrant(label, st.TurnProfile.SurfaceID, st.CommandEffects, auth.Offered, vars)...)
	checkClaimsCached(cache, rKey, coordinatingROAuthKey(auth.Digest, st.CoordinatingReadOnly()), func(v string) { sum.Violations = append(sum.Violations, v) }, func() []string {
		viols := checkClaimsOnce(s, label, promptText, auth, st.SessionMode, st.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
		if roViols := checkCoordinatingReadOnlyRender(label, promptText, st, auth, viols); len(roViols) > 0 {
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, roViols...)
		}
		return viols
	})
	return nil
}

func renderCoordinatorStanding(
	ctx context.Context,
	s *Stock,
	engine *prompts.FileTemplateEngine,
	unitCat promptunit.Catalog,
	st hoststate.CoordinatorState,
	auth hoststate.TurnAuthority,
	skillsList []skills.Skill,
	variantIdx int,
	cache *hoststate.RenderCache,
) (text, key string, vars map[string]any, err error) {
	vars, err = buildCoordinatorStandingVars(st, auth.Reader, skillsList, prompts.ExecutionModePromptTransition{}, variantIdx%2 == 0)
	if err != nil {
		return "", "", nil, err
	}
	unitIDs := selectedUnitIDs(unitCat, auth.Reader.Selection())
	templates := append([]string{st.TurnProfile.SurfaceTemplate}, st.TurnProfile.ModeRefs...)
	keyVars := vars
	var renderer prompts.UnitRenderer = engine
	if !hasSiteOverlayFiles(s.Site) {
		refs := append([]string{surface.CoordinatorCoreTemplate, st.TurnProfile.SurfaceTemplate}, coordinatorModeRefs(st.TurnProfile)...)
		refs = append(refs, selectedUnitRefs(unitCat, auth.Reader.Selection())...)
		inputs := overlayRenderInputs(s, st.Overlay)
		keyVars = inputs.project(vars, refs...)
		renderer = reusingRenderer{engine: engine, inputs: inputs, cache: cache, revision: engineRev(s, st.Overlay)}
	}
	key = renderCacheKeyForVars("standing:"+strings.Join(templates, ",")+":"+s.Site, engineRev(s, st.Overlay), unitIDs, keyVars)
	text, _, err = cache.RenderOrReuse(key, func() (string, error) {
		return renderStandingFromVars(ctx, renderer, unitCat, st.TurnProfile, auth.Reader.Selection(), vars)
	})
	if err != nil {
		return "", "", nil, err
	}
	return text, key, vars, nil
}

// standingDrift reports each progress of the workers that alone changes the
// standing prompt of st. The provider caches that prompt as the front of every
// request, so such a change makes it read the whole chat again. The law does not
// see a change of surface, which selects another prompt on purpose, nor a fact
// that only the host's own caller puts into the prompt.
func standingDrift(st hoststate.CoordinatorState, render func(hoststate.CoordinatorState) (string, error)) ([]string, error) {
	variants, err := hoststate.WorkerProgressVariants(st)
	if err != nil {
		return nil, err
	}
	want, err := render(st)
	if err != nil {
		return nil, err
	}
	var drift []string
	for _, v := range variants {
		got, err := render(v)
		if err != nil {
			return nil, err
		}
		if got != want {
			drift = append(drift, v.ID+": the standing prompt changes with the progress of the workers")
		}
	}
	return drift, nil
}

// renderRunStateVariants renders st's standing prompt under each active run
// state. Once per authority it checks that the run state left the frozen
// authority unchanged, so the variants are checked against auth.
func renderRunStateVariants(
	ctx context.Context,
	s *Stock,
	bundle overlayEngineBundle,
	st hoststate.CoordinatorState,
	auth hoststate.TurnAuthority,
	skillsList []skills.Skill,
	variantIdx int,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	cache *hoststate.RenderCache,
	authChecked map[string]bool,
	sum *CartesianSummary,
) error {
	variants, err := hoststate.RunStateVariants(st)
	if err != nil || len(variants) == 0 {
		return err
	}
	if !authChecked[auth.Digest] {
		authChecked[auth.Digest] = true
		for _, v := range variants {
			vAuth, fErr := hoststate.FreezeTurnAuthority(ctx, v)
			if fErr != nil {
				return fErr
			}
			if vAuth.Digest != auth.Digest || vAuth.Reader.Fingerprint() != auth.Reader.Fingerprint() {
				sum.Violations = append(sum.Violations, fmt.Sprintf("%s: the run state changed the turn authority", v.ID))
			}
		}
	}
	for _, v := range variants {
		sum.markCase("coordinator:" + v.ID)
		if err := renderAndCheckCoordinatorStandingPrompt(ctx, s, bundle.engine, bundle.unitCat, v, auth, skillsList, variantIdx, resolveNamed, cache, sum); err != nil {
			return err
		}
	}
	return nil
}

func mergeCoordinatorWorkspaceRoots(occ map[string]any, st hoststate.CoordinatorState) {
	if len(st.Roots) == 0 {
		prompts.MergeWorkspaceRootsVars(occ, nil, "")
		return
	}
	refs := make([]projectroot.RootRef, len(st.Roots))
	activeID := st.ActiveRootID
	for i, r := range st.Roots {
		refs[i] = r.Ref
		if activeID == "" && r.Ref.IsPrimary {
			activeID = r.Ref.ID
		}
	}
	prompts.MergeWorkspaceRootsVars(occ, refs, activeID)
}

func buildCoordinatorStandingVars(
	st hoststate.CoordinatorState,
	reader prompts.Reader,
	skillsList []skills.Skill,
	transition prompts.ExecutionModePromptTransition,
	withGlobsAndVerify bool,
) (map[string]any, error) {
	occ := cloneBaseSpawnVars()
	mergeCoordinatorWorkspaceRoots(occ, st)
	verifyCmd := ""
	if withGlobsAndVerify && st.RootCount > 0 {
		verifyCmd = "./task test:digest"
		occ["read_globs"] = []string{"internal/**", "pkg/**"}
		if reader.Held()["command_mutation"] {
			occ["write_globs"] = []string{"internal/app/**", "pkg/api/**"}
		}
	}
	transition.DirectWorkReturns = st.DirectWorkReturns
	if err := prompts.MergeCoordinatorPromptVars(st.TurnProfile.SurfaceID, transition, verifyCmd, occ); err != nil {
		return nil, err
	}
	mergeAdmittedSkillsIntoVars(occ, reader, skillsList)
	if err := capability.MergeForTurn(occ, reader, st.SpawnAllowlist); err != nil {
		return nil, err
	}
	return prompts.Vars(reader, stripReaderFactKeys(occ))
}

var admittedSkillVarsMemo sync.Map

func mergeAdmittedSkillsIntoVars(occ map[string]any, reader prompts.Reader, skillsList []skills.Skill) {
	mKey := reader.Fingerprint() + "|" + skillsKey(skillsList)
	if cached, ok := admittedSkillVarsMemo.Load(mKey); ok {
		maps.Copy(occ, cached.(map[string]any))
		return
	}
	var views []prompts.AgentSkillView
	for _, sk := range skillsList {
		if !sk.Project && toolvocab.SkillToolsOfferedForReader(sk, reader) {
			views = append(views, prompts.AgentSkillView{
				Name:        sk.Name,
				Description: strings.TrimSpace(sk.Description),
			})
		}
	}
	surfaceVars := prompts.AgentPromptSurfaceTemplateVars(prompts.AgentPromptSurface{
		FullCatalog: true,
		Skills:      views,
	})
	admittedSkillVarsMemo.Store(mKey, surfaceVars)
	maps.Copy(occ, surfaceVars)
}

func selectedUnitRefs(cat promptunit.Catalog, sel promptunit.Selection) []string {
	rendered := cat.Rendered(sel)
	var refs []string
	for _, slot := range promptunit.Slots() {
		for _, u := range rendered[slot] {
			refs = append(refs, u.Ref)
		}
	}
	return refs
}

func selectedUnitIDs(cat promptunit.Catalog, sel promptunit.Selection) []string {
	rendered := cat.Rendered(sel)
	var ids []string
	for _, slot := range promptunit.Slots() {
		for _, u := range rendered[slot] {
			ids = append(ids, u.ID)
		}
	}
	return ids
}

func renderStandingFromVars(
	ctx context.Context,
	renderer prompts.UnitRenderer,
	unitCat promptunit.Catalog,
	profile surface.TurnProfile,
	sel promptunit.Selection,
	baseVars map[string]any,
) (string, error) {
	vars := maps.Clone(baseVars)
	blocks, err := prompts.RenderUnitSlots(ctx, renderer, unitCat, sel, vars)
	if err != nil {
		return "", err
	}
	prompts.MergeUnitVars(vars, blocks)
	var parts []string
	for _, ref := range append([]string{surface.CoordinatorCoreTemplate}, coordinatorModeRefs(profile)...) {
		if ref == "" {
			continue
		}
		chunk, rErr := renderer.RenderUnit(ctx, ref, vars)
		if rErr != nil {
			return "", rErr
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if profile.SurfaceTemplate != "" {
		chunk, rErr := renderer.RenderUnit(ctx, profile.SurfaceTemplate, vars)
		if rErr != nil {
			return "", rErr
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func coordinatorModeRefs(profile surface.TurnProfile) []string {
	out := make([]string, 0, len(profile.ModeRefs))
	for _, m := range profile.ModeRefs {
		out = append(out, surface.ModeTemplateRef(m))
	}
	return out
}

func engineRev(s *Stock, overlay hoststate.PackOverlay) string {
	if overlay.Catalog != nil {
		return overlay.Catalog.Revision
	}
	return s.Catalog.Revision
}

func renderAndCheckToolProcedures(
	ctx context.Context,
	s *Stock,
	injRenderer *prompts.InjectRenderer,
	idLabel, rev string,
	coordState *hoststate.CoordinatorState,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	cache *hoststate.RenderCache,
	sum *CartesianSummary,
) error {
	units, err := inject.ToolProcedureUnits(injRenderer, auth.Reader)
	if err != nil {
		return err
	}
	unitIDs := make([]string, len(units))
	for i, u := range units {
		unitIDs[i] = u.ID
	}
	vars, err := prompts.Vars(auth.Reader, map[string]any{"offered_tools": auth.Reader.Offered()})
	if err != nil {
		return err
	}
	rKey := renderCacheKeyForVars("toolproc:"+s.Site, rev, unitIDs, vars)
	procText, _, err := cache.RenderOrReuse(rKey, func() (string, error) {
		return inject.RenderToolProceduresBlock(ctx, injRenderer, "sess-proc", auth.Reader)
	})
	if err != nil {
		return err
	}
	sum.CoordinatorProcCount++
	if strings.TrimSpace(procText) == "" {
		return nil
	}
	label := fmt.Sprintf("tool-procedures (%s)", idLabel)
	authKey := coordinatingROAuthKey(auth.Digest, coordState != nil && coordState.CoordinatingReadOnly())
	checkClaimsCached(cache, rKey, authKey, func(v string) { sum.Violations = append(sum.Violations, v) }, func() []string {
		viols := checkClaimsOnce(s, label, procText, auth, mode, posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
		if coordState != nil {
			if roViols := checkCoordinatingReadOnlyRender(label, procText, *coordState, auth, viols); len(roViols) > 0 {
				sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, roViols...)
			}
		}
		return viols
	})
	return nil
}

func checkProjectedToolDescriptions(
	s *Stock,
	stateID string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	sum *CartesianSummary,
) {
	blocks := toolvocabtest.HostAuthoredToolDescriptions(auth.Metas)
	evalCtx := toolvocabtest.ClaimEvaluationContext{
		Catalog:           s.Names,
		Prunable:          s.Prunable,
		Vocab:             s.Vocab,
		Self:              auth.ActorAuthority(),
		SessionMode:       mode,
		Posture:           posture,
		ResolveNamedAgent: resolveNamed,
	}
	for _, d := range blocks {
		sum.ToolDescriptionCount++
		lbl := fmt.Sprintf("projected %s.%s (%s)", d.Tool, d.FieldPath, stateID)
		cb := toolvocabtest.ClaimBlock{
			Label:   lbl,
			Subject: toolvocabtest.SubjectSelfNow(),
			Text:    d.Text,
		}
		for _, v := range toolvocabtest.EvaluateClaimBlock(evalCtx, cb) {
			sum.Violations = append(sum.Violations, fmt.Sprintf("%s names `%s`: %s", lbl, v.Claim, v.Reason))
		}
	}
}

func checkSkillRenderClaims(
	s *Stock,
	renders []SkillRender,
	cache *hoststate.RenderCache,
	sum *CartesianSummary,
) {
	sum.SkillClaims.Rendered = len(renders)
	for _, sr := range renders {
		parts := make([]string, len(sr.Parts))
		for i, p := range sr.Parts {
			parts[i] = p.Text
		}
		joined := strings.Join(parts, "\n")
		label := fmt.Sprintf("skill %s as read by %s", sr.Skill.Name, sr.Reader)
		rKey := hoststate.RenderCacheKey("cskill:"+sr.Skill.Name, s.Catalog.Revision, nil, map[string]any{"body": joined})
		checkClaimsCached(cache, rKey, sr.Authority.Digest, func(v string) {
			sum.Violations = append(sum.Violations, v)
			sum.SkillClaims.Violations = append(sum.SkillClaims.Violations, v)
		}, func() []string {
			return checkClaimsOnce(s, label, joined, *sr.Authority, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
		})
	}
}

func runCoordinatorStandingBoundaryVariants(
	ctx context.Context,
	s *Stock,
	states []hoststate.CoordinatorState,
	skillsList []skills.Skill,
	resolver *namedWorkerResolver,
	sum *CartesianSummary,
) error {
	transitions := []prompts.ExecutionModePromptTransition{
		{ExecutionModePrevious: "orchestrate", ExecutionModeEntered: "investigate", ExecutionModeLeft: "orchestrate"},
		{ExecutionModePrevious: "investigate", ExecutionModeEntered: "orchestrate", ExecutionModeLeft: "investigate"},
		{ExecutionModePrevious: "orchestrate", ExecutionModeEntered: "wrapup", ExecutionModeLeft: "orchestrate"},
		{ExecutionModePrevious: "wrapup", ExecutionModeEntered: "investigate", ExecutionModeLeft: "wrapup"},
	}
	var sample hoststate.CoordinatorState
	var auth hoststate.TurnAuthority
	for _, st := range states {
		if !st.Excluded && st.PackOverlayID == "stock" && st.SessionMode == api.SessionModeAgent &&
			st.Posture == api.SessionPostureBuild && st.TurnProfile.SurfaceID == "implement_investigate" &&
			st.RootCount == 1 {
			candidate, err := hoststate.FreezeTurnAuthority(ctx, st)
			if err != nil {
				return err
			}
			if !slices.Contains(candidate.Offered, "task") || !slices.Contains(candidate.Offered, "instruct_worker") {
				continue
			}
			sample = st
			auth = candidate
			break
		}
	}
	if !auth.Reader.Valid() {
		return fmt.Errorf("standing boundary variants need a stock investigate coordinator with task and worker messaging")
	}
	engine := s.Engine()
	unitCat, err := prompts.UnitCatalogForEngine(engine)
	if err != nil {
		return err
	}
	resolveNamed := resolver.forCoordinatorState(sample)
	for _, tr := range transitions {
		vars, vErr := buildCoordinatorStandingVars(sample, auth.Reader, skillsList, tr, true)
		if vErr != nil {
			return vErr
		}
		// Include host-resources, multi-root omitted count, and partial skill catalog variants.
		vars["agent_host_resources"] = []map[string]any{
			{
				"category": "Local tooling",
				"resources": []map[string]any{
					{"id": "go", "access": "allow", "guidance": "prefer"},
					{"id": "docker", "access": "ask", "guidance": "ask"},
					{"id": "kubectl", "access": "allow", "guidance": "avoid"},
					{"id": "aws", "access": "deny", "guidance": "deny"},
				},
			},
			{
				"category":  "",
				"resources": []map[string]any{{"id": "git", "access": "allow"}},
			},
		}
		vars["agent_host_resource_uses"] = []map[string]any{
			{"resource": "docker", "label": "local service", "capabilities": []string{"local_listen", "loopback_connect"},
				"ports": []int{5432, 5433}, "through": []string{"docker", "podman", "node"}},
			{"resource": "go", "label": "standalone check", "alone": true, "through": []string{"go"}},
		}
		vars["host_unconfined"] = tr.ExecutionModeEntered == "orchestrate"
		vars["agent_host_resources_omitted"] = 2
		prompts.SetWorkspaceRootRows(vars, []map[string]any{
			{"variable": "checkout", "label": "checkout", "is_active": true},
			{"variable": "config", "label": "Config", "requires_exact_approval": true},
		}, 1)
		if tr.ExecutionModeEntered == "orchestrate" {
			vars["full_skill_catalog"] = false
			vars["surface_card_label"] = "orchestrate"
			vars["finish_note"] = "Summarize verified findings concisely."
		}
		text, rErr := renderStandingFromVars(ctx, engine, unitCat, sample.TurnProfile, auth.Reader.Selection(), vars)
		if rErr != nil {
			return rErr
		}
		sum.CoordinatorPromptCount++
		lbl := "standing-boundary/" + tr.ExecutionModeEntered
		if msg := checkDirectWorkReturnsInput(sample.DirectWorkReturns, lbl, vars); msg != "" {
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, msg)
		}
		viols := checkClaimsOnce(s, lbl, text, auth, sample.SessionMode, sample.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
		sum.Violations = append(sum.Violations, viols...)
		if roViols := checkCoordinatingReadOnlyRender(lbl, text, sample, auth, viols); len(roViols) > 0 {
			sum.CoordinatingReadOnlyViolations = append(sum.CoordinatingReadOnlyViolations, roViols...)
		}
	}

	sum.markCase("investigate delegation with read-only roster and without worker messaging")
	offered := slices.DeleteFunc(slices.Clone(auth.Offered), func(name string) bool { return name == "instruct_worker" })
	reader, err := auth.Reader.Restricted(offered)
	if err != nil {
		return err
	}
	sample.SpawnAllowlist = prompts.ReadOnlyAgents(sample.SpawnAllowlist)
	vars, err := buildCoordinatorStandingVars(sample, reader, skillsList, prompts.ExecutionModePromptTransition{}, true)
	if err != nil {
		return err
	}
	vars["session_scratch_dir"] = ""
	text, err := renderStandingFromVars(ctx, engine, unitCat, sample.TurnProfile, reader.Selection(), vars)
	if err != nil {
		return err
	}
	sum.CoordinatorPromptCount++
	if reads, _ := vars["spawn_read_agent_ids"].([]string); len(reads) == 0 {
		sum.Violations = append(sum.Violations, "investigate delegation needs a read worker in the constrained roster")
	}
	if writes, _ := vars["spawn_write_agent_ids"].([]string); len(writes) != 0 {
		sum.Violations = append(sum.Violations, "investigate delegation admitted write workers to a read-only roster")
	}
	if !slices.ContainsFunc(unitCat.Rendered(reader.Selection())[promptunit.SlotExecution], func(u promptunit.Unit) bool {
		return slices.Contains(u.Attaches, "task")
	}) {
		sum.Violations = append(sum.Violations, "investigate delegation selected no execution unit that attaches to task")
	}
	restricted := auth
	restricted.Reader = reader
	restricted.Offered = offered
	restricted.Metas = slices.DeleteFunc(slices.Clone(auth.Metas), func(meta tools.ToolMeta) bool { return !slices.Contains(offered, meta.Name) })
	restricted.PostLoadSchemas = nil
	sum.Violations = append(sum.Violations, checkClaimsOnce(s, "standing-boundary/without worker messaging", text, restricted,
		sample.SessionMode, sample.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)...)
	return renderCoordinatorEditGrants(ctx, s, sum)
}

// A schema override can independently withhold each local-service grant.
// Render through a real worker projection, including the no-grants variant.
func renderWorkerRunnerCapabilities(ctx context.Context, s *Stock, sum *CartesianSummary) error {
	meta, ok := s.Schemas.ToolMeta("command")
	if !ok {
		return fmt.Errorf("missing command schema for worker capability projections")
	}
	host := prompts.HostFacts{SessionMode: string(api.SessionModeAgent), Profiles: s.Profiles, Schemas: s.Schemas, RootCount: 1, HasGit: true, WorkerLeg: true}
	for _, removed := range [][]string{
		nil,
		{"capability_request.local_listen"},
		{"capability_request.loopback_connect"},
		{"capability_request.local_listen", "capability_request.loopback_connect"},
	} {
		reader, err := prompts.NewReader(host, prompts.TurnProjection{
			ProfileID: "implement", Declared: true, Offered: []string{"command"},
			ProjectedSchemas: map[string]map[string]any{"command": withoutFields(meta.ArgsSchema, removed...)},
		})
		if err != nil {
			return err
		}
		if _, err := prompts.RenderPersona(ctx, s.Engine(), "implementer", reader, workerPersonaOccurrence(reader, nil)); err != nil {
			return err
		}
		sum.markCase(fmt.Sprintf("implementer command projection without %v", removed))
		sum.WorkerArtifactCount++
	}
	return nil
}

func renderUnreadableRecords(ctx context.Context, s *Stock, sum *CartesianSummary) error {
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: s.Profiles, Schemas: s.Schemas, RootCount: 1,
		RecordsUnreadable: true,
	}, prompts.TurnProjection{ProfileID: "implement", Declared: true})
	if err != nil {
		return err
	}
	vars, err := prompts.Vars(reader, nil)
	if err != nil {
		return err
	}
	if _, err := s.Engine().Render(ctx, "partials/workspace-roots.md", vars); err != nil {
		return err
	}
	sum.markCase("unreadable session database")
	return nil
}

func runWorkerPersonaAndInjectMatrix(
	ctx context.Context,
	s *Stock,
	cache *hoststate.RenderCache,
	sum *CartesianSummary,
) error {
	if err := renderWorkerRunnerCapabilities(ctx, s, sum); err != nil {
		return err
	}
	if err := renderUnreadableRecords(ctx, s, sum); err != nil {
		return err
	}
	engine := s.Engine()
	injRenderer := prompts.NewInjectRenderer(engine)
	checkedDesc := map[string]bool{}
	pairs, err := cachedWorkerPairs()
	if err != nil {
		return err
	}
	for idx, wp := range pairs {
		ws, auth := wp.ws, wp.auth
		sum.markCase("worker:" + ws.ID)
		if ws.Overlay.ID == "stock" {
			checkPythonFloor("worker:"+ws.ID, auth, sum)
		}
		wEngine := engineForOverlay(s, ws.Overlay)
		wRev := s.Catalog.Revision
		if ws.Overlay.Catalog != nil {
			wRev = ws.Overlay.Catalog.Revision
		}
		if rendersWorkerPersona(ws) {
			if err := observeTaughtPrograms(ctx, wEngine, "worker:"+ws.ID, wRev, ws.ParentSessionMode, auth, cache, sum); err != nil {
				return err
			}
			wSkills, sErr := overlaySkills(s, ws.Overlay)
			if sErr != nil {
				return sErr
			}
			// Every worker renders the plain persona; alternate workers also
			// render it with host resources and a finish note.
			plain := workerPersonaOccurrence(auth.Reader, wSkills)
			variants := []map[string]any{plain}
			if idx%2 == 0 {
				withResources := maps.Clone(plain)
				withResources["agent_host_resources"] = []map[string]any{
					{"category": "Runtime", "resources": []map[string]any{{"id": "python3", "access": "allow"}}},
				}
				withResources["finish_note"] = "Return evidence handles in complete_leg."
				variants = append(variants, withResources)
			}
			if readerFact(auth.Reader, "can_request_command_verify") {
				withVerify := maps.Clone(plain)
				withVerify["verify_command"] = "go test ./..."
				variants = append(variants, withVerify)
			}
			for vIdx, occ := range variants {
				fullVars, vErr := prompts.Vars(auth.Reader, stripReaderFactKeys(occ))
				if vErr != nil {
					return vErr
				}
				rKey := renderCacheKeyForVars("wpersona:"+ws.AgentID+":"+s.Site, wRev, nil, fullVars)
				text, _, rErr := cache.RenderOrReuse(rKey, func() (string, error) {
					return prompts.RenderPersona(ctx, wEngine, ws.AgentID, auth.Reader, occ)
				})
				if rErr != nil {
					return rErr
				}
				sum.WorkerArtifactCount++
				if vIdx == 0 {
					sum.PlainPersonas.Rendered++
				}
				label := fmt.Sprintf("worker persona %s (%s)", ws.AgentID, ws.ID)
				checkClaimsCached(cache, rKey, auth.Digest, func(v string) {
					sum.Violations = append(sum.Violations, v)
					if vIdx == 0 {
						sum.PlainPersonas.Violations = append(sum.PlainPersonas.Violations, v)
					}
				}, func() []string {
					return checkClaimsOnce(s, label, text, auth, ws.ParentSessionMode, ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
				})
			}
		}

		wInjRenderer := injRenderer
		if wEngine != engine {
			wInjRenderer = prompts.NewInjectRenderer(wEngine)
		}
		if err := renderAndCheckToolProcedures(ctx, s, wInjRenderer, "worker:"+ws.ID, wRev, nil, auth, ws.ParentSessionMode, ws.Posture, nil, cache, sum); err != nil {
			return err
		}
		if !checkedDesc[auth.Digest] {
			checkedDesc[auth.Digest] = true
			checkProjectedToolDescriptions(s, ws.ID, auth, ws.ParentSessionMode, ws.Posture, nil, sum)
		}
	}
	return nil
}

// RenderCoordinatorStandingForTest renders the coordinator standing prompt and attached
// units for st with an optional verifyCmd, matching production standing assembly.
func RenderCoordinatorStandingForTest(
	ctx context.Context,
	s *Stock,
	st hoststate.CoordinatorState,
	verifyCmd string,
) (string, error) {
	auth, err := hoststate.FreezeTurnAuthority(ctx, st)
	if err != nil {
		return "", err
	}
	skillsList, err := StockSkills(s)
	if err != nil {
		return "", err
	}
	engine := engineForOverlay(s, st.Overlay)
	unitCat, err := prompts.UnitCatalogForEngine(engine)
	if err != nil {
		return "", err
	}
	vars, err := buildCoordinatorStandingVars(st, auth.Reader, skillsList, prompts.ExecutionModePromptTransition{}, false)
	if err != nil {
		return "", err
	}
	if verifyCmd != "" {
		occ := cloneBaseSpawnVars()
		mergeCoordinatorWorkspaceRoots(occ, st)
		if mErr := prompts.MergeCoordinatorPromptVars(st.TurnProfile.SurfaceID, prompts.ExecutionModePromptTransition{}, verifyCmd, occ); mErr != nil {
			return "", mErr
		}
		mergeAdmittedSkillsIntoVars(occ, auth.Reader, skillsList)
		if cErr := capability.MergeForTurn(occ, auth.Reader, st.SpawnAllowlist); cErr != nil {
			return "", cErr
		}
		vars, err = prompts.Vars(auth.Reader, stripReaderFactKeys(occ))
		if err != nil {
			return "", err
		}
	}
	return renderStandingFromVars(ctx, engine, unitCat, st.TurnProfile, auth.Reader.Selection(), vars)
}

// EvaluateClaimsForTest checks text against auth the way the matrix does.
func EvaluateClaimsForTest(
	s *Stock,
	label, text string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	subject toolvocabtest.ClaimSubject,
	checkBackticks bool,
) []string {
	return checkClaimsOnce(s, label, text, auth, mode, posture, subject, nil, nil, nil, checkBackticks)
}

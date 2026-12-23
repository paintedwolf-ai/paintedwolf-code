package promptrender_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

type fuzzOverlayBundle struct {
	overlay   hoststate.PackOverlay
	stock     *promptrender.Stock
	engine    *prompts.FileTemplateEngine
	injRender *prompts.InjectRenderer
	anchorReg *anchor.Registry
	skills    []skills.Skill
	oarLoader *oar.Loader
	oarRules  *oar.RuleSet
	rejRules  []*oar.Rule
	oarRender *oar.Renderer
}

type fuzzWorkerEnv struct {
	domains       *hoststate.SeedDomains
	overlays      []fuzzOverlayBundle
	factTypes     map[string]string
	capFacts      map[string]bool
	confirmedRuns atomic.Int64
}

var loadFuzzEnvOnce = sync.OnceValues(func() (*fuzzWorkerEnv, error) {
	ctx := context.Background()
	domains, err := hoststate.DefaultSeedDomains()
	if err != nil {
		return nil, err
	}
	baseStock, err := promptrender.LoadStock(ctx)
	if err != nil {
		return nil, err
	}
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(baseStock.Engine()))
	moduleRoot := configlayout.FindModuleRoot()
	repoRoot := filepath.Dir(moduleRoot)
	schemaDir := filepath.Join(repoRoot, "schemas")
	if err := anchorcatalog.InstallBundled(); err != nil {
		return nil, err
	}
	if err := oar.InstallEngineDeclarationBundled(schemaDir); err != nil {
		return nil, err
	}
	declPath := filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "anchors", "oar-profile.yaml")
	rawDecl, err := os.ReadFile(declPath)
	if err != nil {
		return nil, err
	}
	decl, err := oar.ParseEngineDeclaration(rawDecl)
	if err != nil {
		return nil, err
	}
	factTypes := make(map[string]string, len(decl.HostFacts))
	probeGC := oar.NewGuardContext()
	tools.RegisterRecoveryFacts(ctx, probeGC)
	for _, hf := range decl.HostFacts {
		factTypes[hf.Name] = hf.Type
		if err := probeGC.Ensure(hf.Name); err != nil {
			return nil, err
		}
	}
	capFacts := map[string]bool{
		"command_operation_reachable": true,
		"admitted_command_forms":      true,
		"session_mode":                true,
		"session_posture":             true,
		"session_role":                true,
		"worker_leg":                  true,
		"rejection_code":              true,
	}
	for k := range probeGC.ObservationData {
		capFacts[k] = true
	}

	bundles := make([]fuzzOverlayBundle, 0, len(domains.Overlays))
	for _, ov := range domains.Overlays {
		st := *baseStock
		st.Catalog = ov.Catalog
		eng := st.Engine()
		skList, diags := extpacks.LoadEffectiveSkills(ov.Catalog)
		if extpacks.HasErrorDiagnostic(diags) {
			return nil, fmt.Errorf("load skills for overlay %s: %+v", ov.ID, diags)
		}
		var eligibleSkills []skills.Skill
		for _, sk := range skList {
			if !sk.Project && strings.TrimSpace(sk.Metadata["authoring_reference"]) != "true" {
				eligibleSkills = append(eligibleSkills, sk)
			}
		}
		slices.SortFunc(eligibleSkills, func(a, b skills.Skill) int {
			return strings.Compare(a.Name, b.Name)
		})

		hintCfg, err := guidance.LoadHintConfigStock()
		if err != nil {
			return nil, err
		}
		loader, err := oar.NewLoader(schemaDir)
		if err != nil {
			return nil, err
		}
		loader.SetToolSchemas(baseStock.Schemas)
		loader.SetDetectors(oar.HostDetectors(nil))
		rs, err := loader.LoadEffectivePolicyWithCatalog(ov.Catalog)
		if err != nil {
			return nil, err
		}
		var rejRules []*oar.Rule
		for _, r := range rs.All() {
			if r != nil && r.Anchor == oar.AnchorToolRejected && len(oarcore.ConjunctValues(r.When, "paintedwolf.rejection_code")) > 0 {
				rejRules = append(rejRules, r)
			}
		}
		slices.SortFunc(rejRules, func(a, b *oar.Rule) int {
			return strings.Compare(a.Qualified(), b.Qualified())
		})
		anchorReg, err := anchor.LoadRegistryFromConfigRootWithCatalogAndRules(ov.Catalog, rs)
		if err != nil {
			return nil, err
		}
		bundles = append(bundles, fuzzOverlayBundle{
			overlay:   ov,
			stock:     &st,
			engine:    eng,
			injRender: prompts.NewInjectRenderer(eng),
			anchorReg: anchorReg,
			skills:    eligibleSkills,
			oarLoader: loader,
			oarRules:  rs,
			rejRules:  rejRules,
			oarRender: oar.NewRenderer(guidance.NewStaticRejectFormatter(hintCfg), noopNudgeFormatter{}),
		})
	}
	// Mirror production's per-session overlay anchor resolver (app/build_oar.go)
	// so fuzz session IDs resolve bindings against their overlay's anchor.Registry
	// while non-fuzz session IDs fall through to DefaultRegistry().
	overlayAnchors := make(map[string]*anchor.Registry, len(bundles)*2)
	for _, b := range bundles {
		overlayAnchors["wsess-fuzz:"+b.overlay.ID] = b.anchorReg
		overlayAnchors["sess-fuzz-inj:"+b.overlay.ID] = b.anchorReg
	}
	anchor.SetAnchorsFor(func(_ context.Context, sessionID string) *anchor.Registry {
		return overlayAnchors[sessionID]
	})
	return &fuzzWorkerEnv{domains: domains, overlays: bundles, factTypes: factTypes, capFacts: capFacts}, nil
})

// FuzzCaseReport captures replay and audit metadata for one two-turn fuzz execution.
type FuzzCaseReport struct {
	CorpusHex            string `json:"corpus_hex"`
	DecoderVersion       uint8  `json:"decoder_version"`
	CatalogRevision      string `json:"catalog_revision"`
	Recipient            string `json:"recipient"`
	TurnACoords          string `json:"turn_a_coords"`
	TurnBCoords          string `json:"turn_b_coords"`
	SelectedContribution string `json:"selected_contribution"`
	MatchedContribution  string `json:"matched_contribution,omitempty"`
	OAROutcome           string `json:"oar_outcome,omitempty"`
	OmittedOutcome       bool   `json:"omitted_outcome,omitempty"`
	Excluded             bool   `json:"excluded,omitempty"`
	ExcludedReason       string `json:"excluded_reason,omitempty"`
	PropertyExecuted     bool   `json:"property_executed"`
	FailedProperty       string `json:"failed_property,omitempty"`
}

const fuzzTransitionFamilyCount = 6

func mutateCoordinatorSeed(d *hoststate.SeedDomains, s hoststate.CoordinatorSeed, axisSel, valSel uint8) hoststate.CoordinatorSeed {
	out := s
	switch axisSel % 12 {
	case 0:
		out.SessionMode = d.SessionModes[(slices.Index(d.SessionModes, s.SessionMode)+1+int(valSel))%len(d.SessionModes)]
	case 1:
		out.Posture = d.Postures[int(valSel)%len(d.Postures)].ID
	case 2:
		out.SurfaceID = d.Surfaces[int(valSel)%len(d.Surfaces)].ID
	case 3:
		out.RootTopology = d.RootTopologies[int(valSel)%len(d.RootTopologies)]
	case 4:
		out.Loading = d.LoadingModes[int(valSel)%len(d.LoadingModes)]
	case 5:
		out.ApprovalPosture = d.ApprovalPostures[int(valSel)%len(d.ApprovalPostures)]
	case 6:
		out.TempState = d.TempStates[int(valSel)%len(d.TempStates)]
	case 7:
		out.MCPState = d.MCPStates[int(valSel)%len(d.MCPStates)]
	case 8:
		out.CommandExternalHidden = !s.CommandExternalHidden
	case 9:
		out.WebSearch = !s.WebSearch
	case 10:
		out.Vision = !s.Vision
	case 11:
		if len(d.WorkflowStates) > 0 {
			out.WorkflowState = d.WorkflowStates[int(valSel)%len(d.WorkflowStates)]
		}
	}
	return out
}

func mutateWorkerSeed(d *hoststate.SeedDomains, s hoststate.WorkerSeed, axisSel, valSel uint8) hoststate.WorkerSeed {
	out := s
	ov := d.Overlays[s.OverlayIndex]
	switch axisSel % 13 {
	case 0:
		if len(ov.WorkerAgents) > 0 {
			out.AgentID = ov.WorkerAgents[int(valSel)%len(ov.WorkerAgents)].ID
		}
	case 1:
		out.Posture = d.Postures[int(valSel)%len(d.Postures)].ID
	case 2:
		out.BranchView = d.WorkerBranches[int(valSel)%len(d.WorkerBranches)]
	case 3:
		out.Loading = d.WorkerLoadings[int(valSel)%len(d.WorkerLoadings)]
	case 4:
		out.ParentSessionMode = d.SessionModes[int(valSel)%len(d.SessionModes)]
		out.ParentUpgradedAskToAgent = out.ParentUpgradedAskToAgent && out.ParentSessionMode == api.SessionModeAsk
	case 5:
		out.CommandExternalHidden = !s.CommandExternalHidden
	case 6:
		out.ApprovalPosture = d.ApprovalPostures[int(valSel)%len(d.ApprovalPostures)]
	case 7:
		if out.RootCount == 2 {
			out.SecondaryRootGit = !s.SecondaryRootGit
		}
	case 8:
		out.MCPState = d.MCPStates[int(valSel)%len(d.MCPStates)]
	case 9:
		out.WebSearch = !s.WebSearch
	case 10:
		out.Vision = !s.Vision
	case 11:
		out.TempState = d.TempStates[int(valSel)%len(d.TempStates)]
	case 12:
		if out.RootCount == 2 {
			out.RootCount = 1
			out.SecondaryRootGit = false
		} else {
			out.RootCount = 2
		}
	}
	return out
}

// executeFuzzRecipientCase runs one deterministic two-turn recipient case.
func executeFuzzRecipientCase(ctx context.Context, env *fuzzWorkerEnv, data []byte, wsDir string) (FuzzCaseReport, error) {
	capped := data
	if len(capped) > hoststate.SeedByteLength {
		capped = capped[:hoststate.SeedByteLength]
	}
	rep := FuzzCaseReport{
		CorpusHex:      hex.EncodeToString(capped),
		DecoderVersion: hoststate.SeedCodecVersion,
	}
	sc, err := env.domains.Decode(data)
	if err != nil {
		rep.FailedProperty = "decode_seed"
		return rep, err
	}
	isWorker := sc.Worker
	numChanges := int(sc.Tail.ChangeCount) % 3
	familyIdx := int(sc.Tail.Family) % fuzzTransitionFamilyCount
	itemSel := int(sc.Tail.Item)
	changes := sc.Tail.Changes

	if !isWorker {
		rep.Recipient = "coordinator"
		seedA := sc.Coordinator
		seedB := seedA
		for _, ch := range changes[:numChanges] {
			seedB = mutateCoordinatorSeed(env.domains, seedB, ch.Axis, ch.Value)
		}
		stA, err := hoststate.ResolveCoordinatorSeed(env.domains, seedA)
		if err != nil {
			rep.FailedProperty = "resolve_turn_a"
			return rep, err
		}
		stB, err := hoststate.ResolveCoordinatorSeed(env.domains, seedB)
		if err != nil {
			rep.FailedProperty = "resolve_turn_b"
			return rep, err
		}
		rep.TurnACoords = stA.ID
		rep.TurnBCoords = stB.ID
		bundle := env.overlays[seedA.OverlayIndex]
		rep.CatalogRevision = bundle.overlay.Catalog.Revision
		if stA.Excluded || stB.Excluded {
			reason := stA.ExcludedReason
			if reason == "" {
				reason = stB.ExcludedReason
			}
			if strings.TrimSpace(reason) == "" {
				rep.FailedProperty = "excluded_without_production_reason"
				return rep, fmt.Errorf("excluded state lacked production reason: A=%s B=%s", stA.ID, stB.ID)
			}
			rep.Excluded = true
			rep.ExcludedReason = reason
			return rep, nil
		}
		return runCoordinatorTwoTurnProperties(ctx, env, bundle, stA, stB, familyIdx, itemSel, wsDir, rep)
	}

	rep.Recipient = "worker"
	if !sc.WorkerRoute {
		rep.Excluded = true
		rep.ExcludedReason = "overlay_has_no_worker_agents"
		return rep, nil
	}
	seedA := sc.WorkerSeed
	seedB := seedA
	for _, ch := range changes[:numChanges] {
		seedB = mutateWorkerSeed(env.domains, seedB, ch.Axis, ch.Value)
	}
	stA, err := hoststate.ResolveWorkerSeed(ctx, env.domains, seedA)
	if err != nil {
		rep.FailedProperty = "resolve_worker_a"
		return rep, err
	}
	stB, err := hoststate.ResolveWorkerSeed(ctx, env.domains, seedB)
	if err != nil {
		rep.FailedProperty = "resolve_worker_b"
		return rep, err
	}
	rep.TurnACoords = stA.ID
	rep.TurnBCoords = stB.ID
	bundle := env.overlays[seedA.OverlayIndex]
	rep.CatalogRevision = bundle.overlay.Catalog.Revision
	if stA.Excluded || stB.Excluded {
		reason := stA.ExcludedReason
		if reason == "" {
			reason = stB.ExcludedReason
		}
		if strings.TrimSpace(reason) == "" {
			rep.FailedProperty = "excluded_worker_without_reason"
			return rep, fmt.Errorf("excluded worker state lacked production reason: A=%s B=%s", stA.ID, stB.ID)
		}
		rep.Excluded = true
		rep.ExcludedReason = reason
		return rep, nil
	}
	return runWorkerTwoTurnProperties(ctx, env, bundle, stA, stB, familyIdx, itemSel, rep)
}

func runCoordinatorTwoTurnProperties(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	stA, stB hoststate.CoordinatorState,
	familyIdx, itemSel int,
	wsDir string,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	authA, err := hoststate.FreezeTurnAuthority(ctx, stA)
	if err != nil {
		rep.FailedProperty = "freeze_authority_a"
		return rep, err
	}
	authB, err := hoststate.FreezeTurnAuthority(ctx, stB)
	if err != nil {
		rep.FailedProperty = "freeze_authority_b"
		return rep, err
	}

	switch familyIdx {
	case 0:
		occ := []jobOccKind{occRunning, occExitedOnly, occNoJob}[itemSel%3]
		rep.SelectedContribution = "coordinator_assembly+command_jobs:" + string(occ)
		jobs := fixedJobSnapshots(occ, jobClock)

		warmEng := newMutableCoordFuzzEngine(bundle, stA, authA, jobs)
		if _, err := assembleCoordTurn(ctx, warmEng, stA, wsDir); err != nil {
			rep.FailedProperty = "render_turn_a_warm"
			return rep, err
		}
		warmEng.retarget(stB, authB, jobs)
		warmB, err := assembleCoordTurn(ctx, warmEng, stB, wsDir)
		if err != nil {
			rep.FailedProperty = "render_turn_b_warm"
			return rep, err
		}

		freshEng := newMutableCoordFuzzEngine(bundle, stB, authB, jobs)
		freshB, err := assembleCoordTurn(ctx, freshEng, stB, wsDir)
		if err != nil {
			rep.FailedProperty = "render_turn_b_fresh"
			return rep, err
		}

		if err := compareMessagesAndProvenance(warmB, freshB); err != nil {
			rep.FailedProperty = "warm_vs_fresh_provenance_parity"
			return rep, err
		}
		evalAuthB := authB
		if len(jobs) > 0 {
			promotedB, pErr := hoststate.FreezeTurnAuthorityWithResources(ctx, stB, toolcontract.ResourcePresence{CommandJobs: true})
			if pErr != nil {
				rep.FailedProperty = "freeze_authority_b_jobs"
				return rep, pErr
			}
			evalAuthB = promotedB
		}

		hostBlocksB := newlyDeliveredHostInstructions(warmB, "")
		for _, blk := range hostBlocksB {
			if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/coord ("+stB.ID+")", blk, evalAuthB, stB.SessionMode, stB.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
				rep.FailedProperty = "turn_b_claim_authority"
				return rep, fmt.Errorf("claim violation on %s: %v", stB.ID, viols[0])
			}
		}
		if err := verifyJobGuidanceActions(bundle.stock.Names, hostBlocksB, jobs, evalAuthB); err != nil {
			rep.FailedProperty = "turn_b_job_occurrence_obligation"
			return rep, fmt.Errorf("state=%s instruction=command_output: %w", stB.ID, err)
		}
		if occ == occNoJob {
			rep.OmittedOutcome = true
		}

	case 1:
		return runSkillTwoTurnFuzzCheck(env, bundle, stA.ID, stB.ID, authA, authB, stA.SessionMode, stB.SessionMode, stA.Posture, stB.Posture, itemSel, rep)

	case 2:
		resA, err := promptrender.CoordinatorNamedAgentResolver(ctx, bundle.stock, stA)
		if err != nil {
			rep.FailedProperty = "resolve_named_agent_a"
			return rep, err
		}
		resB, err := promptrender.CoordinatorNamedAgentResolver(ctx, bundle.stock, stB)
		if err != nil {
			rep.FailedProperty = "resolve_named_agent_b"
			return rep, err
		}
		return runOARTwoTurnFuzzCheck(ctx, env, bundle, stA.ID, stB.ID, "coordinator", stA.TurnProfile.SurfaceID, stB.TurnProfile.SurfaceID, "coordinator", "coordinator", authA, authB, stA.SessionMode, stB.SessionMode, stA.Posture, stB.Posture, resA, resB, itemSel, rep)

	case 3:
		return runCoordinatorInjectTwoTurnFuzzCheck(ctx, env, bundle, stA, stB, authA, authB, itemSel, rep)

	case 4:
		return runCoordinatorKickTwoTurnFuzzCheck(ctx, env, bundle, stA, stB, authA, authB, itemSel, rep)

	case 5:
		return runCompactionTwoTurnFuzzCheck(ctx, env, bundle, stA.ID, stB.ID, authA, authB, stA.SessionMode, stB.SessionMode, stA.Posture, stB.Posture, false, itemSel, rep)
	}

	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func runWorkerTwoTurnProperties(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	stA, stB hoststate.WorkerState,
	familyIdx, itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	authA, err := hoststate.FreezeWorkerAuthority(ctx, stA)
	if err != nil {
		rep.FailedProperty = "freeze_worker_authority_a"
		return rep, err
	}
	authB, err := hoststate.FreezeWorkerAuthority(ctx, stB)
	if err != nil {
		rep.FailedProperty = "freeze_worker_authority_b"
		return rep, err
	}

	switch familyIdx {
	case 0:
		occ := []jobOccKind{occRunning, occExitedOnly, occNoJob}[itemSel%3]
		rep.SelectedContribution = "worker_persona+command_jobs:" + stB.AgentID + ":" + string(occ)
		jobs := fixedJobSnapshots(occ, jobClock)

		warmCache := hoststate.NewRenderCache()
		_, err := renderWorkerPromptWithCache(bundle, warmCache, stA, authA)
		if err != nil {
			rep.FailedProperty = "render_worker_a_warm"
			return rep, err
		}
		warmPersonaB, err := renderWorkerPromptWithCache(bundle, warmCache, stB, authB)
		if err != nil {
			rep.FailedProperty = "render_worker_b_warm"
			return rep, err
		}
		freshCache := hoststate.NewRenderCache()
		freshPersonaB, err := renderWorkerPromptWithCache(bundle, freshCache, stB, authB)
		if err != nil {
			rep.FailedProperty = "render_worker_b_fresh"
			return rep, err
		}
		if warmPersonaB != freshPersonaB {
			rep.FailedProperty = "worker_warm_vs_fresh_parity"
			return rep, fmt.Errorf("worker persona warm vs fresh mismatch on %s", stB.ID)
		}
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/worker ("+stB.ID+")", warmPersonaB, authB, stB.ParentSessionMode, stB.Posture, toolvocabtest.SubjectSelfNow(), true); len(viols) > 0 {
			rep.FailedProperty = "worker_turn_b_claim_authority"
			return rep, fmt.Errorf("worker claim violation on %s: %v", stB.ID, viols[0])
		}
		jobBlock := inject.RenderCommandJobsBlock(ctx, bundle.injRender, authB.Reader, authB.Schemas["wait"], "sess-fuzz-w", jobs, nil, jobClock, "worker:"+stB.AgentID)
		var blocks []string
		if jobBlock != "" {
			blocks = []string{jobBlock}
		}
		if err := verifyJobGuidanceActions(bundle.stock.Names, blocks, jobs, authB); err != nil {
			rep.FailedProperty = "worker_job_occurrence_obligation"
			return rep, err
		}
		if occ == occNoJob {
			rep.OmittedOutcome = true
		}

	case 1:
		return runSkillTwoTurnFuzzCheck(env, bundle, stA.ID, stB.ID, authA, authB, stA.ParentSessionMode, stB.ParentSessionMode, stA.Posture, stB.Posture, itemSel, rep)

	case 2:
		workerNoDelegate := func(prof string) func(string) (toolvocabtest.ActorAuthority, error) {
			return func(agentID string) (toolvocabtest.ActorAuthority, error) {
				return toolvocabtest.ActorAuthority{}, fmt.Errorf("worker profile %s cannot delegate to %q", prof, agentID)
			}
		}
		return runOARTwoTurnFuzzCheck(ctx, env, bundle, stA.ID, stB.ID, "worker", "", "", stA.ToolProfile, stB.ToolProfile, authA, authB, stA.ParentSessionMode, stB.ParentSessionMode, stA.Posture, stB.Posture, workerNoDelegate(stA.ToolProfile), workerNoDelegate(stB.ToolProfile), itemSel, rep)

	case 3:
		return runWorkerInjectTwoTurnFuzzCheck(ctx, env, bundle, stA, stB, authA, authB, itemSel, rep)

	case 4:
		return runWorkerKickTwoTurnFuzzCheck(ctx, env, bundle, stA, stB, authA, authB, itemSel, rep)

	case 5:
		return runCompactionTwoTurnFuzzCheck(ctx, env, bundle, stA.ID, stB.ID, authA, authB, stA.ParentSessionMode, stB.ParentSessionMode, stA.Posture, stB.Posture, true, itemSel, rep)
	}

	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func fixedJobSnapshots(occ jobOccKind, now time.Time) []bgprocess.JobSnapshot {
	switch occ {
	case occRunning:
		return []bgprocess.JobSnapshot{{
			Handle: "cmd-7", Mode: bgprocess.JobModeBackground, OriginTool: "command",
			StartedAt: now.Add(-5 * time.Second),
		}}
	case occExitedOnly:
		return []bgprocess.JobSnapshot{{
			Handle: "cmd-8", Mode: bgprocess.JobModeBackground, OriginTool: "command",
			StartedAt: now.Add(-12 * time.Second), Exited: true, ExitCode: 2, Refusals: 1,
		}}
	default:
		return nil
	}
}

type mutableCoordFuzzEngine struct {
	mu     sync.Mutex
	st     hoststate.CoordinatorState
	auth   hoststate.TurnAuthority
	jobs   []bgprocess.JobSnapshot
	engine *assembly.AssemblyEngine
}

type dynamicSelection struct {
	fn func() map[string]bool
}

func (d dynamicSelection) LoadedTools(string) map[string]bool {
	src := d.fn()
	out := make(map[string]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func (dynamicSelection) FullCatalog(string) bool { return false }

func newMutableCoordFuzzEngine(bundle fuzzOverlayBundle, st hoststate.CoordinatorState, auth hoststate.TurnAuthority, jobs []bgprocess.JobSnapshot) *mutableCoordFuzzEngine {
	m := &mutableCoordFuzzEngine{st: st, auth: auth, jobs: slices.Clone(jobs)}
	eng := &assembly.AssemblyEngine{}
	eng.SetDeps(assembly.AssemblyDeps{
		Prompts: bundle.engine,
		Injects: bundle.injRender,
		TurnReader: func(ctx context.Context, _ *api.Session, _ []api.Message, _ inject.CoordinatorTurnFrame) (prompts.Reader, error) {
			m.mu.Lock()
			st, auth, jobs := m.st, m.auth, len(m.jobs) > 0
			m.mu.Unlock()
			if !jobs {
				return auth.Reader, nil
			}
			// Live jobs promote their handle tools on the request.
			promoted, err := hoststate.FreezeTurnAuthorityWithResources(ctx, st, toolcontract.ResourcePresence{CommandJobs: true})
			return promoted.Reader, err
		},
		Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		SessionView: func(context.Context, *api.Session) *catalogview.View {
			m.mu.Lock()
			cur := m.st
			m.mu.Unlock()
			_, narrowed, err := hoststate.ExecutorForOverlay(cur.Overlay, cur.Posture, false, cur.WebSearch, cur.CommandExternalHidden, cur.MCPState)
			if err != nil {
				return &catalogview.View{Catalog: bundle.overlay.Catalog, ToolProfiles: bundle.overlay.Profiles, ToolSchemas: bundle.overlay.Schemas}
			}
			return &catalogview.View{Catalog: bundle.overlay.Catalog, ToolProfiles: narrowed, ToolSchemas: bundle.overlay.Schemas}
		},
		Selection: dynamicSelection{fn: func() map[string]bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.st.Loaded
		}},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.st.ImplementState
		},
		EffectivePromptSurface: func(context.Context, *api.Session) prompts.AgentPromptSurface {
			m.mu.Lock()
			cur := m.st
			m.mu.Unlock()
			return prompts.AgentPromptSurface{
				Posture:               cur.ApprovalPosture,
				CommandExternalHidden: cur.CommandExternalHidden,
				SessionScratchDir:     cur.SessionScratchDir,
			}
		},
		CoordinatorFrame: dynamicCoordFrame{fn: func(sess *api.Session) api.CoordinatorRunContext {
			m.mu.Lock()
			cur := m.st
			m.mu.Unlock()
			return hoststate.NormalizeCoordinatorRunContext(cur, sess, []api.Message{{Role: api.MessageRoleUser, Content: "Proceed with current inspection."}})
		}},
		WebSearchEnabled: func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.st.WebSearch
		},
		WorkspaceRoots: func(_ context.Context, sess *api.Session) ([]map[string]any, int, string, int) {
			m.mu.Lock()
			cur := m.st
			m.mu.Unlock()
			if sess == nil || cur.RootCount == 0 || strings.TrimSpace(sess.WorkspacePath) == "" {
				return nil, 0, "", 0
			}
			return ensureWorkspaceTopologyDirs(sess.WorkspacePath, cur.RootCount, cur.HasGit, cur.HasAnyGitRoot)
		},
		CommandJobs: func(string) []bgprocess.JobSnapshot {
			m.mu.Lock()
			defer m.mu.Unlock()
			return slices.Clone(m.jobs)
		},
	})
	m.engine = eng
	return m
}

type dynamicCoordFrame struct {
	fn func(*api.Session) api.CoordinatorRunContext
}

func (d dynamicCoordFrame) BuildCoordinatorTurnFrame(_ context.Context, _ string, sess *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: d.fn(sess)}, nil
}

func (m *mutableCoordFuzzEngine) retarget(st hoststate.CoordinatorState, auth hoststate.TurnAuthority, jobs []bgprocess.JobSnapshot) {
	m.mu.Lock()
	m.st = st
	m.auth = auth
	m.jobs = slices.Clone(jobs)
	m.mu.Unlock()
}

func assembleCoordTurn(ctx context.Context, m *mutableCoordFuzzEngine, st hoststate.CoordinatorState, wsDir string) ([]api.Message, error) {
	ws := wsDir
	if st.RootCount == 0 {
		ws = ""
	}
	sess := &api.Session{
		ID: "sess-fuzz-coord", ProjectID: "proj-fuzz", WorkspacePath: ws,
		AgentType: prompts.CoordinatorProfileID,
		Posture:   st.Posture, Mode: st.SessionMode,
	}
	m.engine.BeginPromptTurn(sess.ID, "")
	return m.engine.BuildCompletionMessages(ctx, sess, []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "Proceed with current inspection."},
	}, nil)
}

var liveElapsedAttrRe = regexp.MustCompile(`\belapsed=[0-9a-z.<]+`)

func normalizeVolatileJobElapsed(s string) string {
	return liveElapsedAttrRe.ReplaceAllString(s, "elapsed=<live>")
}

func normalizePartsElapsed(parts []api.MessageContentPart) []api.MessageContentPart {
	if len(parts) == 0 {
		return parts
	}
	out := slices.Clone(parts)
	for i := range out {
		if out[i].Source == "command_jobs" {
			out[i].Content = normalizeVolatileJobElapsed(out[i].Content)
		}
	}
	return out
}

func compareMessagesAndProvenance(warm, fresh []api.Message) error {
	if len(warm) != len(fresh) {
		return fmt.Errorf("warm message count %d != fresh %d", len(warm), len(fresh))
	}
	for i := range warm {
		w, f := warm[i], fresh[i]
		if w.Role != f.Role || w.Origin != f.Origin || w.Authority != f.Authority || w.TrustTier != f.TrustTier {
			return fmt.Errorf("msg[%d] provenance mismatch: warm=(%s,%s,%s,%s) fresh=(%s,%s,%s,%s)",
				i, w.Role, w.Origin, w.Authority, w.TrustTier, f.Role, f.Origin, f.Authority, f.TrustTier)
		}
		wContent, fContent := w.Content, f.Content
		if strings.Contains(wContent, "## Live handles") && strings.Contains(fContent, "## Live handles") {
			wContent = normalizeVolatileJobElapsed(wContent)
			fContent = normalizeVolatileJobElapsed(fContent)
		}
		if wContent != fContent || !reflect.DeepEqual(normalizePartsElapsed(w.ContentParts), normalizePartsElapsed(f.ContentParts)) {
			return fmt.Errorf("msg[%d] content/parts warm vs fresh mismatch", i)
		}
	}
	return nil
}

func renderWorkerPromptWithCache(bundle fuzzOverlayBundle, cache *hoststate.RenderCache, st hoststate.WorkerState, auth hoststate.TurnAuthority) (string, error) {
	if st.ParentSessionMode == api.SessionModeAsk && st.MutationCapable {
		return "", nil
	}
	occ := spawn.PolicyTemplateVars()
	merged, err := prompts.Vars(auth.Reader, occ)
	if err != nil {
		return "", err
	}
	key := hoststate.RenderCacheKey("wpersona:"+st.AgentID, bundle.overlay.Catalog.Revision, nil, merged)
	text, _, err := cache.RenderOrReuse(key, func() (string, error) {
		return prompts.RenderPersona(context.Background(), bundle.engine, st.AgentID, auth.Reader, occ)
	})
	if err != nil {
		return "", err
	}
	return text, cache.CheckAuthority(key, auth.Digest, func() error { return nil })
}

func runSkillTwoTurnFuzzCheck(
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	idA, idB string,
	authA, authB hoststate.TurnAuthority,
	modeA, modeB api.SessionMode,
	postA, postB api.SessionPosture,
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	if len(bundle.skills) == 0 {
		rep.SelectedContribution = "skill:<none>"
		env.confirmedRuns.Add(1)
		rep.PropertyExecuted = true
		return rep, nil
	}
	sk := bundle.skills[itemSel%len(bundle.skills)]
	rep.SelectedContribution = "skill:" + sk.Name

	checkTurn := func(turnID string, auth hoststate.TurnAuthority, mode api.SessionMode, post api.SessionPosture, cache *hoststate.RenderCache) (string, bool, error) {
		if !toolvocab.SkillToolsOfferedForReader(sk, auth.Reader) {
			return "", false, nil
		}
		vars, err := prompts.SkillVars(auth.Reader)
		if err != nil {
			return "", false, err
		}
		vars["configuration"] = map[string]any{}
		key := hoststate.RenderCacheKey("skill:"+sk.Name, bundle.overlay.Catalog.Revision, nil, vars)
		rendered, _, err := cache.RenderOrReuse(key, func() (string, error) {
			tpl, cErr := pongoplain.Compile(sk.Body)
			if cErr != nil {
				return "", cErr
			}
			return pongoplain.ExecuteDetached(tpl, vars)
		})
		if err != nil {
			return "", false, err
		}
		if err := cache.CheckAuthority(key, auth.Digest, func() error { return nil }); err != nil {
			return "", false, err
		}
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/skill/"+sk.Name+" ("+turnID+")", rendered, auth, mode, post, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
			return "", true, fmt.Errorf("skill %s claim violation on %s: %v", sk.Name, turnID, viols[0])
		}
		return rendered, true, nil
	}

	warmCache := hoststate.NewRenderCache()
	if _, _, err := checkTurn(idA, authA, modeA, postA, warmCache); err != nil {
		rep.FailedProperty = "skill_turn_a"
		return rep, err
	}
	warmTextB, admittedWarm, err := checkTurn(idB, authB, modeB, postB, warmCache)
	if err != nil {
		rep.FailedProperty = "skill_turn_b_warm"
		return rep, err
	}
	freshTextB, admittedFresh, err := checkTurn(idB, authB, modeB, postB, hoststate.NewRenderCache())
	if err != nil {
		rep.FailedProperty = "skill_turn_b_fresh"
		return rep, err
	}
	if admittedWarm != admittedFresh || warmTextB != freshTextB {
		rep.FailedProperty = "skill_warm_vs_fresh_parity"
		return rep, fmt.Errorf("skill %s warm vs fresh mismatch on %s", sk.Name, idB)
	}
	if !admittedWarm {
		rep.OmittedOutcome = true
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func callsSliceEqual(a, b []toolreach.Call) bool {
	return slices.EqualFunc(a, b, func(x, y toolreach.Call) bool { return reflect.DeepEqual(x, y) })
}

type oarFuzzTurnResult struct {
	outcome    string
	policyRule string
	body       string
	nextCalls  []toolreach.Call
}

func runOARTwoTurnFuzzCheck(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	idA, idB, role, surfA, surfB, profA, profB string,
	authA, authB hoststate.TurnAuthority,
	modeA, modeB api.SessionMode,
	postA, postB api.SessionPosture,
	resolveNamedA, resolveNamedB func(string) (toolvocabtest.ActorAuthority, error),
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	if len(bundle.rejRules) == 0 {
		rep.SelectedContribution = "oar:<none>"
		rep.OAROutcome = "omitted"
		rep.OmittedOutcome = true
		env.confirmedRuns.Add(1)
		rep.PropertyExecuted = true
		return rep, nil
	}
	rule := bundle.rejRules[itemSel%len(bundle.rejRules)]
	codes := oarcore.ConjunctValues(rule.When, "paintedwolf.rejection_code")
	code := codes[0]
	rep.SelectedContribution = "oar:tool.rejected:" + rule.Qualified()

	stepObs, removeStepObs := oarproducers.InstallScopedNextStepObserver(bundle.oarRules)
	defer removeStepObs()

	newIsolatedBlockPlane := func() *toolfeedback.BlockPlane {
		pipe := oar.NewGuardPipeline(bundle.oarRules, bundle.oarLoader, oar.NewCounterStore())
		pipe.SetDetectors(oar.HostDetectors(nil))
		pipe.EnableAnchor(oar.AnchorToolRejected)
		return &toolfeedback.BlockPlane{Pipeline: pipe, Renderer: bundle.oarRender}
	}

	evalTurn := func(
		bp *toolfeedback.BlockPlane,
		turnID, surf, prof string,
		auth hoststate.TurnAuthority,
		mode api.SessionMode,
		post api.SessionPosture,
		resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	) (oarFuzzTurnResult, string, error) {
		if len(rule.Audience) > 0 && !slices.Contains(rule.Audience, prof) {
			return oarFuzzTurnResult{outcome: "omitted"}, "", nil
		}
		invoked := "command"
		selTools := rule.Tools()
		if len(selTools) == 0 {
			selTools = oarcore.ConjunctValues(rule.When, "tool")
		}
		if len(selTools) > 0 {
			invoked = ""
			for _, st := range selTools {
				if slices.Contains(auth.Offered, st) {
					invoked = st
					break
				}
			}
			if invoked == "" {
				return oarFuzzTurnResult{outcome: "omitted"}, "", nil
			}
		} else if len(auth.Offered) > 0 {
			invoked = auth.Offered[0]
		}
		parentID := ""
		if role == "worker" {
			parentID = "coord-fuzz-parent"
		}
		cctx := curationctx.WithSession(toolreach.WithRequest(ctx, auth.Reach), curationctx.Session{
			SessionID: "sess-oar-fuzz", ParentSessionID: parentID,
			Posture: string(post), Mode: string(mode), Surface: surf,
		})
		if slices.Contains(rule.RequiresFacts, "paintedwolf.mcp_error_code") {
			mcpTool := ""
			for _, tName := range auth.Offered {
				if strings.HasPrefix(tName, "mcp_") {
					mcpTool = tName
					break
				}
			}
			if mcpTool == "" {
				return oarFuzzTurnResult{outcome: "omitted"}, "", nil
			}
			invoked = mcpTool
		}
		data := map[string]any{
			"need": "read", "command": "plain", "path": "vendor/sdk.7z", "target": "a.go",
			"handle": "cmd-1", "handles_text": "held-1", "limit": int64(4), "worker": "impl-1",
			"overlay_id": "ov-1", "workflow_work_id": "work-1", "state": "working", "phase": "work",
			"url": "https://example.com", "query": "main", "symbol": "Run", "reason": "fixture",
			"rejection_reason": "reset", "format": "toml", "kind": "comment", "line": "3",
			"old_string_chars": int64(10), "total_lines": int64(50),
			"change_count": int64(1), "replacement_matches": int64(0), "replacement_line": int64(0),
			"http_method": "GET", "http_requests_started": int64(1), "http_responses_received": int64(1),
			"http_last_status": int64(503), "retryable": true, "code": code,
			"extract_allowed": []string{".zip", ".tar", ".tar.gz"}, "extract_format_cause": "unsupported_suffix",
			"extract_invalid_format": false, "extract_rejected_value": ".7z",
			"rule_unit_id": "approvals/rules/deny-fixture", "rule_pack_id": "acme/watchdog",
			"rule_scope": "project", "rule_category": "command", "rule_pattern": "plain*",
			"error_code": "MCP_SERVER_UNAVAILABLE", "field": "path",
		}
		for _, rf := range rule.RequiresFacts {
			short := strings.TrimPrefix(rf, "paintedwolf.")
			if !strings.HasPrefix(rf, "paintedwolf.") || env.capFacts[short] {
				continue
			}
			if _, exists := data[short]; exists {
				continue
			}
			switch env.factTypes[rf] {
			case "string":
				data[short] = "fixture"
			case "integer":
				data[short] = int64(1)
			case "boolean":
				data[short] = false
			case "string_list":
				data[short] = []string{"fixture"}
			}
		}
		if ops := oarcore.ConjunctValues(rule.When, "paintedwolf.operation"); len(ops) > 0 {
			op := ops[0]
			if slices.Contains(auth.Offered, op) {
				invoked = op
			} else {
				hasCmd := slices.Contains(auth.Offered, "command")
				admissible := hasCmd
				switch op {
				case "http_request":
					admissible = hasCmd && auth.Reader.Held()[toolcontract.ReachCommandNetworkEgress]
				case "write", "edit", "replace_lines", "code_rewrite", "jq_edit", "restore_version":
					admissible = hasCmd && auth.Reader.Held()[toolcontract.ReachCommandMutation]
				}
				if !admissible {
					return oarFuzzTurnResult{outcome: "omitted"}, "", nil
				}
				invoked = op
			}
			data["operation"] = op
		}
		natOps := oarcore.ConjunctValues(rule.When, "paintedwolf.native_operation")
		if len(natOps) > 0 {
			natOp := natOps[0]
			if !slices.Contains(auth.Offered, "command") {
				return oarFuzzTurnResult{outcome: "omitted"}, "", nil
			}
			if (natOp == "edit" || natOp == "jq_edit") && !auth.Reader.Held()[toolcontract.ReachCommandMutation] {
				return oarFuzzTurnResult{outcome: "omitted"}, "", nil
			}
			if natOp == "http_request" && !auth.Reader.Held()[toolcontract.ReachCommandNetworkEgress] {
				return oarFuzzTurnResult{outcome: "omitted"}, "", nil
			}
			data["native_operation"] = natOp
			invoked = "command"
		}
		rejectCode, _ := registered.Lookup(code)
		reject := &toolrejection.ToolReject{Code: rejectCode, Data: data, ArgumentValidation: slices.Contains(rule.RequiresFacts, "paintedwolf.arg_validation_errors")}
		if code == "HTTP_REQUEST_FAILED" {
			delete(data, "redirect_secret_references")
			switch {
			case slices.Contains(auth.Offered, "python") && (role == "worker" || !oarproducers.NativeHTTPAvailable(auth)):
				invoked = "python"
				reject = pyhttpfixture.WorkerHTTPFailure()
			case oarproducers.NativeHTTPAvailable(auth):
				invoked = "command"
			default:
				return oarFuzzTurnResult{outcome: "omitted"}, "", nil
			}
		}
		stepObs.Clear()
		rErr := oarproducers.RejectObservation(cctx, bp, invoked, prof, "sess-oar-fuzz", nil, reject)
		if rErr == nil {
			return oarFuzzTurnResult{outcome: "omitted"}, "", nil
		}
		ref, ok := guidance.RefusalFromError(rErr)
		if !ok || ref == nil {
			return oarFuzzTurnResult{}, "oar_unexpected_error", fmt.Errorf("OAR %s returned non-refusal error on %s: %w", rule.Qualified(), turnID, rErr)
		}
		obs := oarproducers.ObserveDeliveredRefusal(ref)
		if obs.Kind == oarproducers.RefusalDeliveryFallback {
			return oarFuzzTurnResult{outcome: "fallback", body: obs.Body}, "oar_unexpected_fallback", fmt.Errorf("OAR %s degraded to fallback refusal on %s: %s", rule.Qualified(), turnID, obs.Body)
		}
		if obs.PolicyAnchor != oar.AnchorToolRejected || obs.Body == "" {
			return oarFuzzTurnResult{}, "oar_delivery_observation", fmt.Errorf("OAR %s missing anchor/body metadata on %s (anchor=%q bodyLen=%d)", rule.Qualified(), turnID, obs.PolicyAnchor, len(obs.Body))
		}
		matchedRule, resolvedSteps, hasSteps := stepObs.TakeByQualified(obs.PolicyRule)
		if matchedRule == nil {
			return oarFuzzTurnResult{}, "oar_delivery_observation", fmt.Errorf("OAR refusal reported unknown policy_rule %q on %s", obs.PolicyRule, turnID)
		}
		if hasSteps {
			if !callsSliceEqual(resolvedSteps.Calls, obs.NextCalls) {
				return oarFuzzTurnResult{}, "oar_delivery_observation", fmt.Errorf("OAR %s next_calls mismatch on %s: observed=%v delivered=%v", obs.PolicyRule, turnID, resolvedSteps.Calls, obs.NextCalls)
			}
			stepText := strings.TrimSpace(resolvedSteps.Text)
			insteadDeduped := strings.TrimSpace(ref.Copy["instead"]) == strings.TrimSpace(ref.Copy["fix"]) && !strings.Contains(ref.Copy["fix"], stepText)
			if stepText != "" && !insteadDeduped && !strings.Contains(obs.Body, stepText) {
				return oarFuzzTurnResult{}, "oar_delivery_observation", fmt.Errorf("OAR %s resolved next_steps %q absent from delivered refusal body on %s", obs.PolicyRule, stepText, turnID)
			}
		}
		if len(obs.NextCalls) > 0 && auth.Reach.Status(obs.NextCalls[0].Tool) != toolreach.Callable {
			return oarFuzzTurnResult{}, "oar_delivery_observation", fmt.Errorf("OAR %s first delivered next_call %q is not callable on %s", obs.PolicyRule, obs.NextCalls[0].Text().String(), turnID)
		}
		for _, c := range obs.NextCalls {
			if !strings.Contains(obs.Body, c.Text().String()) {
				return oarFuzzTurnResult{}, "oar_delivery_observation", fmt.Errorf("OAR %s next_call %q absent from delivered body on %s", obs.PolicyRule, c.Text().String(), turnID)
			}
		}
		if viols := promptrender.EvaluateDeliveredRefusalForTest(bundle.stock, "fuzz/oar/"+obs.PolicyRule+" ("+turnID+")", obs, auth, mode, post, resolveNamed); len(viols) > 0 {
			return oarFuzzTurnResult{}, "claim_authority", fmt.Errorf("OAR %s delivered-refusal claim violation on %s: %v", obs.PolicyRule, turnID, viols[0])
		}
		outcome := "matched_other_rule"
		if obs.PolicyRule == rule.Qualified() {
			outcome = "matched_selected_rule"
		}
		return oarFuzzTurnResult{
			outcome:    outcome,
			policyRule: obs.PolicyRule,
			body:       obs.Body,
			nextCalls:  obs.NextCalls,
		}, "", nil
	}

	warmBP := newIsolatedBlockPlane()
	if _, subProp, err := evalTurn(warmBP, idA, surfA, profA, authA, modeA, postA, resolveNamedA); err != nil {
		if subProp == "claim_authority" {
			rep.FailedProperty = "oar_turn_a_claim_authority"
		} else {
			rep.FailedProperty = subProp
		}
		return rep, err
	}
	warmB, subProp, err := evalTurn(warmBP, idB, surfB, profB, authB, modeB, postB, resolveNamedB)
	if err != nil {
		if subProp == "claim_authority" {
			rep.FailedProperty = "oar_turn_b_claim_authority"
		} else {
			rep.FailedProperty = subProp
		}
		return rep, err
	}
	freshB, subProp, err := evalTurn(newIsolatedBlockPlane(), idB, surfB, profB, authB, modeB, postB, resolveNamedB)
	if err != nil {
		if subProp == "claim_authority" {
			rep.FailedProperty = "oar_turn_b_fresh_claim_authority"
		} else {
			rep.FailedProperty = subProp
		}
		return rep, err
	}
	if warmB.outcome != freshB.outcome || warmB.policyRule != freshB.policyRule || warmB.body != freshB.body || !callsSliceEqual(warmB.nextCalls, freshB.nextCalls) {
		rep.FailedProperty = "oar_warm_vs_fresh_parity"
		return rep, fmt.Errorf("OAR %s warm vs fresh mismatch on %s: warm=(%s,%s) fresh=(%s,%s)\nwarmBody=%q\nfreshBody=%q\nwarmCalls=%v freshCalls=%v",
			rule.Qualified(), idB, warmB.outcome, warmB.policyRule, freshB.outcome, freshB.policyRule, warmB.body, freshB.body, warmB.nextCalls, freshB.nextCalls)
	}
	rep.OAROutcome = warmB.outcome
	if warmB.policyRule != "" {
		rep.MatchedContribution = "oar:tool.rejected:" + warmB.policyRule
	}
	if warmB.outcome != "matched_selected_rule" {
		rep.OmittedOutcome = true
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func fuzzRootsForCount(count int) []projectroot.RootRef {
	switch {
	case count <= 0:
		return nil
	case count == 1:
		return []projectroot.RootRef{
			{ID: "r-primary", Label: "primary", Path: "/abs/primary", IsPrimary: true},
		}
	default:
		return []projectroot.RootRef{
			{ID: "r-primary", Label: "primary", Path: "/abs/primary", IsPrimary: true},
			{ID: "r-secondary", Label: "client app", Path: "/abs/client-app"},
		}
	}
}

func runCoordinatorInjectTwoTurnFuzzCheck(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	stA, stB hoststate.CoordinatorState,
	authA, authB hoststate.TurnAuthority,
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	kinds := []string{"turn-state", "board-orientation", "implement-spawn", "tool-procedures", "source-changes"}
	kind := kinds[itemSel%len(kinds)]
	rep.SelectedContribution = "inject:coordinator:" + kind

	sessID := "sess-fuzz-inj:" + bundle.overlay.ID
	renderOne := func(st hoststate.CoordinatorState, auth hoststate.TurnAuthority, cache *hoststate.RenderCache) (string, error) {
		key := hoststate.RenderCacheKey("fuzz-cinj:"+kind+":"+st.ID, bundle.overlay.Catalog.Revision, nil, map[string]any{
			"auth":       auth.Digest,
			"root_count": st.RootCount,
			"has_git":    st.HasGit || st.HasAnyGitRoot,
		})
		text, _, err := cache.RenderOrReuse(key, func() (string, error) {
			switch kind {
			case "turn-state":
				return inject.RenderTurnStateBlock(ctx, bundle.injRender, sessID, inject.TurnStateInjectInput{
					Reader:           auth.Reader,
					ProgressSnapshot: "- [ ] inspect",
					VerifyRequired:   st.Posture == api.SessionPostureBuild,
					Workers: workerroster.Roster{Rows: []workerroster.Row{
						{Name: "w1", Agent: "implementer", State: workerstate.Working},
					}}.Vars(),
				})
			case "board-orientation":
				snap := api.BoardSnapshot{Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12}}
				return inject.RenderBoardOrientationInject(ctx, bundle.injRender, auth.Reader, sessID, snap, packboard.InjectScopeFull, false, true, jobClock)
			case "implement-spawn":
				return inject.RenderImplementSpawnInject(ctx, bundle.injRender, sessID, st.SpawnAllowlist, spawn.MaxInFlightTaskWorkers, auth.Reader, false)
			case "tool-procedures":
				return inject.RenderToolProceduresBlock(ctx, bundle.injRender, sessID, auth.Reader)
			case "source-changes":
				if st.RootCount == 0 {
					return "", nil
				}
				return inject.RenderSourceChangesBlock(ctx, bundle.injRender, auth.Reader, sessID, inject.SourceChangeBrief{
					Files: []inject.SourceChangeFile{{Path: "a.go", Actor: "user", Op: "modify", At: "14:00 UTC", Effects: 1, WorkingSet: true}},
				}), nil
			default:
				return "", nil
			}
		})
		if err != nil {
			return "", err
		}
		return text, cache.CheckAuthority(key, auth.Digest, func() error { return nil })
	}

	warmCache := hoststate.NewRenderCache()
	if _, err := renderOne(stA, authA, warmCache); err != nil {
		rep.FailedProperty = "inject_coord_turn_a"
		return rep, err
	}
	warmB, err := renderOne(stB, authB, warmCache)
	if err != nil {
		rep.FailedProperty = "inject_coord_turn_b_warm"
		return rep, err
	}
	freshB, err := renderOne(stB, authB, hoststate.NewRenderCache())
	if err != nil {
		rep.FailedProperty = "inject_coord_turn_b_fresh"
		return rep, err
	}
	if warmB != freshB {
		rep.FailedProperty = "inject_coord_warm_vs_fresh_parity"
		return rep, fmt.Errorf("coord inject %s warm vs fresh mismatch on %s", kind, stB.ID)
	}
	if strings.TrimSpace(warmB) == "" {
		rep.OmittedOutcome = true
	} else {
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/cinj/"+kind+" ("+stB.ID+")", warmB, authB, stB.SessionMode, stB.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
			rep.FailedProperty = "inject_coord_turn_b_claim_authority"
			return rep, fmt.Errorf("coord inject %s claim violation on %s: %v", kind, stB.ID, viols[0])
		}
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func runWorkerInjectTwoTurnFuzzCheck(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	stA, stB hoststate.WorkerState,
	authA, authB hoststate.TurnAuthority,
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	kinds := []string{"worker-board", "worker-leg", "worker-task-assignment", "worker-task-preamble"}
	workerInjectAnchors := map[string]anchor.ID{
		"worker-board":           anchor.InjectWorkerBoard,
		"worker-leg":             anchor.InjectWorkerLeg,
		"worker-task-assignment": anchor.InjectWorkerTaskAssignment,
		"worker-task-preamble":   anchor.InjectWorkerTaskPreamble,
	}
	kind := kinds[itemSel%len(kinds)]
	rep.SelectedContribution = "inject:worker:" + kind
	sessID := "wsess-fuzz:" + bundle.overlay.ID

	renderOne := func(st hoststate.WorkerState, auth hoststate.TurnAuthority, cache *hoststate.RenderCache) (string, error) {
		if st.ParentSessionMode == api.SessionModeAsk && st.MutationCapable {
			return "", nil
		}
		key := hoststate.RenderCacheKey("fuzz-winj:"+kind+":"+st.ID, bundle.overlay.Catalog.Revision, nil, map[string]any{
			"auth":    auth.Digest,
			"has_git": st.HasGit,
			"elide":   itemSel%2 == 1,
		})
		text, _, err := cache.RenderOrReuse(key, func() (string, error) {
			mode := api.TaskScopeModeRead
			if auth.Reader.Held()["command_mutation"] {
				mode = api.TaskScopeModeWrite
			}
			var out string
			var rErr error
			switch kind {
			case "worker-board":
				out, rErr = inject.RenderWorkerBoardInject(ctx, bundle.injRender, auth.Reader, sessID, api.BoardSnapshot{
					Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12},
				}, packboard.InjectScopeFull, true, false, jobClock)
			case "worker-leg":
				out, rErr = inject.RenderWorkerLegInject(ctx, bundle.injRender, auth.Reader, sessID, inject.WorkerLegContext{
					LegID: "leg-fuzz", AgentType: st.AgentID, WorkflowID: "implement", PhaseID: "execute",
					LegTools: auth.Offered, Checklist: []string{"Verify slice"},
				})
			case "worker-task-assignment":
				atts := []promptattach.ForwardedAttachment{
					{Filename: "brief.pdf", MIME: "application/pdf", Path: "prompt-attachments/brief.pdf", SizeBytes: 1024, Kind: promptattach.ForwardedPayload},
					{Filename: "shot.png", MIME: "image/png", Path: "prompt-attachments/shot.png", SizeBytes: 2048, Kind: promptattach.ForwardedPayload},
				}
				if itemSel%2 == 1 {
					for i := len(atts); i < inject.MaxForwardedAttachments+3; i++ {
						atts = append(atts, promptattach.ForwardedAttachment{
							Filename: fmt.Sprintf("extra-%d.txt", i), MIME: "text/plain",
							Path: fmt.Sprintf("prompt-attachments/extra-%d.txt", i), SizeBytes: 64, Kind: promptattach.ForwardedPayload,
						})
					}
				}
				out, rErr = inject.RenderWorkerTaskAssignment(ctx, bundle.injRender, inject.WorkerTaskAssignmentInput{
					Reader:      auth.Reader,
					SessionID:   sessID,
					WorkerName:  "w-fuzz",
					AgentType:   st.AgentID,
					HasGit:      st.HasGit,
					Charter:     api.WorkerTaskCharter{Goal: "Inspect assigned slice", DoneWhen: []string{"Verified"}},
					Scope:       api.TaskScope{Mode: mode, Paths: []string{"internal/a/**"}},
					Attachments: atts,
				})
			case "worker-task-preamble":
				out, rErr = worker.RenderWorkerTaskPreamble(ctx, bundle.injRender, auth.Reader, sessID, "", []string{"internal/**"}, &api.TaskScope{Mode: mode, Paths: []string{"internal/a/**"}})
			default:
				return "", nil
			}
			// Production's anchor.RenderInformWithReader resolves the session's
			// overlay-scoped anchor.Registry (wired via SetAnchorsFor in
			// app/build_oar.go) and fails closed with "no inform Binding for <id>"
			// (zero fallback text) when an overlay excludes the pack owning that
			// worker inject binding (e.g. painted-wolf/security in without-security).
			if rErr != nil {
				if anchorID, ok := workerInjectAnchors[kind]; ok {
					b, lookupErr := bundle.anchorReg.ResolveInform(anchorID, anchor.MatchContext{Surface: "worker", SessionID: sessID})
					if lookupErr == nil && b == nil && strings.Contains(rErr.Error(), "no inform Binding for "+string(anchorID)) {
						return "", nil
					}
				}
				return "", rErr
			}
			return out, nil
		})
		if err != nil {
			return "", err
		}
		return text, cache.CheckAuthority(key, auth.Digest, func() error { return nil })
	}

	warmCache := hoststate.NewRenderCache()
	if _, err := renderOne(stA, authA, warmCache); err != nil {
		rep.FailedProperty = "inject_worker_turn_a"
		return rep, err
	}
	warmB, err := renderOne(stB, authB, warmCache)
	if err != nil {
		rep.FailedProperty = "inject_worker_turn_b_warm"
		return rep, err
	}
	freshB, err := renderOne(stB, authB, hoststate.NewRenderCache())
	if err != nil {
		rep.FailedProperty = "inject_worker_turn_b_fresh"
		return rep, err
	}
	if warmB != freshB {
		rep.FailedProperty = "inject_worker_warm_vs_fresh_parity"
		return rep, fmt.Errorf("worker inject %s warm vs fresh mismatch on %s", kind, stB.ID)
	}
	if strings.TrimSpace(warmB) == "" {
		rep.OmittedOutcome = true
	} else {
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/winj/"+kind+" ("+stB.ID+")", warmB, authB, stB.ParentSessionMode, stB.Posture, toolvocabtest.SubjectSelfNow(), true); len(viols) > 0 {
			rep.FailedProperty = "inject_worker_turn_b_claim_authority"
			return rep, fmt.Errorf("worker inject %s claim violation on %s: %v", kind, stB.ID, viols[0])
		}
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func runCoordinatorKickTwoTurnFuzzCheck(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	stA, stB hoststate.CoordinatorState,
	authA, authB hoststate.TurnAuthority,
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	kicks := []string{"coordinator-roots-changed", "coordinator-posture-changed", "coordinator-root-detach-canceled"}
	stem := kicks[itemSel%len(kicks)]
	rep.SelectedContribution = "kick:coordinator:" + stem

	kickData := func(before, after hoststate.CoordinatorState) map[string]any {
		switch stem {
		case "coordinator-roots-changed":
			beforeRoots := fuzzRootsForCount(before.RootCount)
			afterRoots := fuzzRootsForCount(after.RootCount)
			change := projectroot.DiffRoots(beforeRoots, afterRoots)
			if !change.ModelVisible() {
				afterRoots = append(slices.Clone(afterRoots), projectroot.RootRef{ID: "r-added", Label: "docs", Path: "/abs/docs"})
				change = projectroot.DiffRoots(beforeRoots, afterRoots)
			}
			return prompts.RootsChangedKickData(change, afterRoots, "")
		case "coordinator-posture-changed":
			return map[string]any{
				"command_external_changed": before.CommandExternalHidden != after.CommandExternalHidden,
			}
		default:
			return map[string]any{"label": "primary"}
		}
	}

	renderOne := func(before, after hoststate.CoordinatorState, auth hoststate.TurnAuthority, cache *hoststate.RenderCache) (string, error) {
		data := kickData(before, after)
		key := hoststate.RenderCacheKey("fuzz-ckick:"+stem+":"+before.ID+"->"+after.ID, bundle.overlay.Catalog.Revision, nil, map[string]any{
			"auth": auth.Digest,
			"data": data,
		})
		text, _, err := cache.RenderOrReuse(key, func() (string, error) {
			return bundle.engine.RenderKick(ctx, auth.Reader, stem, data)
		})
		if err != nil {
			return "", err
		}
		return text, cache.CheckAuthority(key, auth.Digest, func() error { return nil })
	}

	warmCache := hoststate.NewRenderCache()
	if _, err := renderOne(stA, stA, authA, warmCache); err != nil {
		rep.FailedProperty = "kick_coord_turn_a"
		return rep, err
	}
	warmB, err := renderOne(stA, stB, authB, warmCache)
	if err != nil {
		rep.FailedProperty = "kick_coord_turn_b_warm"
		return rep, err
	}
	freshB, err := renderOne(stA, stB, authB, hoststate.NewRenderCache())
	if err != nil {
		rep.FailedProperty = "kick_coord_turn_b_fresh"
		return rep, err
	}
	if warmB != freshB {
		rep.FailedProperty = "kick_coord_warm_vs_fresh_parity"
		return rep, fmt.Errorf("coord kick %s warm vs fresh mismatch on %s", stem, stB.ID)
	}
	if strings.TrimSpace(warmB) == "" {
		rep.OmittedOutcome = true
	} else {
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/ckick/"+stem+" ("+stB.ID+")", warmB, authB, stB.SessionMode, stB.Posture, toolvocabtest.SubjectSelfNow(), false); len(viols) > 0 {
			rep.FailedProperty = "kick_coord_turn_b_claim_authority"
			return rep, fmt.Errorf("coord kick %s claim violation on %s: %v", stem, stB.ID, viols[0])
		}
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func runWorkerKickTwoTurnFuzzCheck(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	stA, stB hoststate.WorkerState,
	authA, authB hoststate.TurnAuthority,
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	kicks := []anchor.ID{anchor.WorkerCloseout, anchor.WorkerCancelCloseout}
	id := kicks[itemSel%len(kicks)]
	rep.SelectedContribution = "kick:worker:" + string(id)

	renderOne := func(st hoststate.WorkerState, auth hoststate.TurnAuthority, cache *hoststate.RenderCache) (string, error) {
		if st.ParentSessionMode == api.SessionModeAsk && st.MutationCapable {
			return "", nil
		}
		key := hoststate.RenderCacheKey("fuzz-wkick:"+string(id)+":"+st.ID, bundle.overlay.Catalog.Revision, nil, map[string]any{
			"auth": auth.Digest,
		})
		text, _, err := cache.RenderOrReuse(key, func() (string, error) {
			// Match production overlay-scoped registration and delivery
			// (anchor.LoadRegistryFromConfigRootWithCatalogAndRules +
			// turnnudges.Service.renderBinding): resolve the inform binding
			// against the overlay's own anchor registry before rendering.
			match := anchor.MatchContext{Surface: "worker", SessionID: "wsess-fuzz"}
			b, err := bundle.anchorReg.ResolveInform(id, match)
			if err != nil {
				return "", err
			}
			if b == nil {
				return "", nil
			}
			gc := oar.NewGuardContext()
			gc.Session.Surface = match.Surface
			if !bundle.anchorReg.WhenMatches(b, gc) {
				return "", nil
			}
			resolved := anchor.ResolvedInform{Binding: b, Registry: bundle.anchorReg}
			if hintText, isHint, _ := resolved.RenderHint(); isHint {
				return hintText, nil
			}
			stem := strings.TrimSpace(b.Render)
			if stem == "" {
				return "", nil
			}
			return bundle.injRender.RenderWithReader(ctx, auth.Reader, stem, map[string]any{
				"worker_name": "w-fuzz",
			})
		})
		if err != nil {
			return "", err
		}
		return text, cache.CheckAuthority(key, auth.Digest, func() error { return nil })
	}

	warmCache := hoststate.NewRenderCache()
	if _, err := renderOne(stA, authA, warmCache); err != nil {
		rep.FailedProperty = "kick_worker_turn_a"
		return rep, err
	}
	warmB, err := renderOne(stB, authB, warmCache)
	if err != nil {
		rep.FailedProperty = "kick_worker_turn_b_warm"
		return rep, err
	}
	freshB, err := renderOne(stB, authB, hoststate.NewRenderCache())
	if err != nil {
		rep.FailedProperty = "kick_worker_turn_b_fresh"
		return rep, err
	}
	if warmB != freshB {
		rep.FailedProperty = "kick_worker_warm_vs_fresh_parity"
		return rep, fmt.Errorf("worker kick %s warm vs fresh mismatch on %s", id, stB.ID)
	}
	if strings.TrimSpace(warmB) == "" {
		rep.OmittedOutcome = true
	} else {
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/wkick/"+string(id)+" ("+stB.ID+")", warmB, authB, stB.ParentSessionMode, stB.Posture, toolvocabtest.SubjectSelfNow(), true); len(viols) > 0 {
			rep.FailedProperty = "kick_worker_turn_b_claim_authority"
			return rep, fmt.Errorf("worker kick %s claim violation on %s: %v", id, stB.ID, viols[0])
		}
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

func runCompactionTwoTurnFuzzCheck(
	ctx context.Context,
	env *fuzzWorkerEnv,
	bundle fuzzOverlayBundle,
	idA, idB string,
	authA, authB hoststate.TurnAuthority,
	modeA, modeB api.SessionMode,
	postA, postB api.SessionPosture,
	isWorker bool,
	itemSel int,
	rep FuzzCaseReport,
) (FuzzCaseReport, error) {
	type compactionCase struct {
		name string
		ref  string
		occ  map[string]any
	}
	cases := []compactionCase{
		{
			name: "continuation-references",
			ref:  "compaction/continuation-record",
			occ: map[string]any{
				"level": "references", "omitted_from_ord": 1, "omitted_through_ord": 6, "through_ord": 10,
				"compacted_sources": []map[string]any{
					compaction.CompactedSource{Tool: "command", Handles: []string{"read#1"}, MessageID: "m-1"}.TemplateVars(10),
				},
				"history_index_call": recallargs.HistoryIndexCall(10),
			},
		},
		{
			name: "continuation-summary",
			ref:  "compaction/continuation-record",
			occ: map[string]any{
				"level": "summary", "summary_through_ord": 8, "through_ord": 10,
				"facts":     []string{"inspected main.go"},
				"completed": []string{"read package"},
				"reacquire": []string{"main.go (read#1)"},
				"compacted_sources": []map[string]any{
					compaction.CompactedSource{Tool: "command", MessageID: "m-2"}.TemplateVars(10),
				},
				"history_index_call": recallargs.HistoryIndexCall(10),
			},
		},
		{
			name: "recall-history-continuation",
			ref:  "recall/history-continuation",
			occ:  map[string]any{},
		},
		{
			name: "recall-record-request",
			ref:  "recall/record-request",
			occ:  map[string]any{"through_ord": 10, "message_id": "m-3"},
		},
	}
	tc := cases[itemSel%len(cases)]
	rep.SelectedContribution = "compaction:" + tc.name
	gr := prompts.NewGuidanceRenderer(bundle.engine)

	renderOne := func(turnID string, auth hoststate.TurnAuthority, cache *hoststate.RenderCache) (string, error) {
		occ := tc.occ
		if tc.name == "continuation-references" && !auth.Plan.Addressable("read") {
			occ = map[string]any{
				"level": "references", "omitted_from_ord": 1, "omitted_through_ord": 6, "through_ord": 10,
				"compacted_sources": []map[string]any{
					compaction.CompactedSource{MessageID: "m-1"}.TemplateVars(10),
				},
				"history_index_call": recallargs.HistoryIndexCall(10),
			}
		}
		key := hoststate.RenderCacheKey("fuzz-compact:"+tc.name+":"+turnID, bundle.overlay.Catalog.Revision, nil, map[string]any{
			"auth": auth.Digest,
		})
		text, _, err := cache.RenderOrReuse(key, func() (string, error) {
			return gr.RenderWithReach(ctx, auth.Reach, tc.ref, occ)
		})
		if err != nil {
			return "", err
		}
		return text, cache.CheckAuthority(key, auth.Digest, func() error { return nil })
	}

	warmCache := hoststate.NewRenderCache()
	if _, err := renderOne(idA, authA, warmCache); err != nil {
		rep.FailedProperty = "compaction_turn_a"
		return rep, err
	}
	warmB, err := renderOne(idB, authB, warmCache)
	if err != nil {
		rep.FailedProperty = "compaction_turn_b_warm"
		return rep, err
	}
	freshB, err := renderOne(idB, authB, hoststate.NewRenderCache())
	if err != nil {
		rep.FailedProperty = "compaction_turn_b_fresh"
		return rep, err
	}
	if warmB != freshB {
		rep.FailedProperty = "compaction_warm_vs_fresh_parity"
		return rep, fmt.Errorf("compaction %s warm vs fresh mismatch on %s", tc.name, idB)
	}
	if strings.TrimSpace(warmB) == "" {
		rep.OmittedOutcome = true
	} else {
		if viols := promptrender.EvaluateClaimsForTest(bundle.stock, "fuzz/compaction/"+tc.name+" ("+idB+")", warmB, authB, modeB, postB, toolvocabtest.SubjectSelfNow(), isWorker); len(viols) > 0 {
			rep.FailedProperty = "compaction_turn_b_claim_authority"
			return rep, fmt.Errorf("compaction %s claim violation on %s: %v", tc.name, idB, viols[0])
		}
	}
	env.confirmedRuns.Add(1)
	rep.PropertyExecuted = true
	return rep, nil
}

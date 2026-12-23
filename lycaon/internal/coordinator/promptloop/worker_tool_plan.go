package promptloop

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

// compileWorkerToolPlan starts from profile-filtered capabilities, never the coordinator roster.
// It also returns the floor, the plan before loaded and resource-implied tools join it.
func (l *promptContext) compileWorkerToolPlan(ctx context.Context, selection offerSelection, sess *api.Session, metas []tools.ToolMeta, activated map[string]bool) (plan, floor toolsurface.Plan) {
	floor = l.workerToolFloor(metas)
	plan = floor
	for name := range activated {
		if plan.Addressable(name) {
			plan = selection.promote(plan, modelcall.ToolActivation, name)
		}
	}
	for _, name := range toolcontract.Implied(l.liveResources(ctx, sess)) {
		if plan.Addressable(name) {
			plan = selection.promote(plan, modelcall.ToolResource, name)
		}
	}
	return plan, floor
}

func (l *promptContext) workerToolFloor(metas []tools.ToolMeta) toolsurface.Plan {
	mcp := tools.PlanMCPTools(metas, nil)
	var immediate, deferred []string
	for _, meta := range metas {
		if !l.webSearchEnabled() && (meta.Name == webresearch.SearchToolName || meta.Name == webresearch.FetchURLToolName) {
			continue
		}
		eager := !meta.Deferred
		if meta.IsMCP() {
			eager = mcp.Eager(meta.Name)
		}
		if eager {
			immediate = append(immediate, meta.Name)
		} else {
			deferred = append(deferred, meta.Name)
		}
	}
	return toolsurface.Compile(immediate, deferred)
}

func (l *promptContext) webSearchEnabled() bool {
	if l == nil || l.Deps.WebSearchEnabled == nil {
		return true
	}
	return l.Deps.WebSearchEnabled()
}

func surfaceAllowsTool(plan toolsurface.Plan, surfaceID, toolName string) bool {
	surfaceID = strings.TrimSpace(surfaceID)
	// Workers and unconfigured hosts have no coordinator surface compile.
	if surfaceID == "" && !plan.Compiled() {
		return true
	}
	return plan.Compiled() && plan.Addressable(toolName)
}

func turnDenialCode(sess *api.Session, tc *tools.ToolContext, name string) policycode.Code {
	turn := &tc.Turn
	allowed := surfaceAllowsTool(turn.TurnToolPlan, turn.TurnSurfaceID, name)
	if !allowed && turn.TurnToolPlan.Compiled() && !sess.IsWorkerChild() &&
		guard.IsCoordinatorProfile(tc.Identity.Agent) && toolcontract.MutatesContent(name) &&
		surfacecatalog.ExecutionMode(turn.TurnSurfaceID) == surfacecatalog.ExecutionModeOrchestrate {
		return policycode.CoordinatorOrchestrateWriteDenied
	}
	if turn.TurnOfferedToolNames != nil && !slices.Contains(turn.TurnOfferedToolNames, name) {
		return policycode.ToolNotOffered
	}
	if !allowed {
		return policycode.CoordinatorToolDenied
	}
	return policycode.Code{}
}

func (l *promptContext) coordinatorToolsForTurn(
	ctx context.Context,
	sess *api.Session,
	profileID string,
	history []api.Message,

	iterIndex, maxIter int,
	frame inject.CoordinatorTurnFrame,
	st *promptLoopTurnState,
) (TurnTools, error) {
	return l.coordinatorToolsForTurnWithLoaded(ctx, sess, profileID, history, iterIndex, maxIter, frame, st, l.activeDeferredTools)
}

func (l *promptContext) coordinatorToolsForTurnWithLoaded(
	ctx context.Context,
	sess *api.Session,
	profileID string,
	history []api.Message,
	iterIndex, maxIter int,
	frame inject.CoordinatorTurnFrame,
	st *promptLoopTurnState,
	loadStanding func(*api.Session) map[string]bool,
) (TurnTools, error) {
	if l == nil {
		return TurnTools{ProfileID: profileID}, nil
	}
	if st != nil && st.proseTurn(sess, iterIndex, maxIter) {
		st.proseFinish = true
	}
	isCoordinator := !sess.IsWorkerChild() && guard.IsCoordinatorProfile(profileID)
	surfaceID := ""
	if isCoordinator {
		turnProfile, implState := l.resolveTurnProfile(ctx, sess, history, frame)
		if st != nil {
			st.turnImplState = implState
			st.turnImplStateLoaded = true
		}
		surfaceID = turnProfile.SurfaceID
	}
	out := TurnTools{ProfileID: profileID, SurfaceID: surfaceID}
	if l.Deps.Policy == nil {
		return out, nil
	}
	selection := newOfferSelection()
	out.selection = selection.decisions
	listCtx := ctx
	if surfaceID != "" {
		listCtx = toolpolicy.WithCoordinatorSurface(ctx, surfaceID)
	}
	all := l.resolveMCPMetas(ctx, sess, l.Deps.Policy.ListForPrompt(listCtx, sess, profileID))
	// Presentation filters cannot revoke a standing grant.
	if l.Deps.ReconcileStandingTools != nil {
		l.Deps.ReconcileStandingTools(ctx, sess, all)
	}
	var activated map[string]bool
	if loadStanding != nil {
		activated = loadStanding(sess)
	}
	out.loadedTools = activated
	if frame.Machine.Compiled() {
		all = tools.HideSkillsReadWhenEmpty(all, frame.Machine.SkillCount)
	}
	var unprojected func(string) (tools.ToolMeta, bool)
	if l.Deps.Tools != nil {
		unprojected = func(name string) (tools.ToolMeta, bool) {
			def, ok := l.Deps.Tools.Definition(name)
			return def.Meta, ok
		}
	}
	if !isCoordinator || profileID != prompts.CoordinatorProfileID {
		plan, floor := l.compileWorkerToolPlan(ctx, selection, sess, all, activated)
		if sess != nil && sess.Mode == api.SessionModeAsk {
			plan = clampAskMode(plan, all)
		}
		selection.withhold(plan, all)
		filtered := make([]tools.ToolMeta, 0, len(all))
		for _, meta := range all {
			if plan.Immediate(meta.Name) {
				filtered = append(filtered, meta)
			}
		}
		filtered = l.orderOffered(sess, filtered, floor)
		if st != nil && st.proseTurn(sess, iterIndex, maxIter) {
			for _, meta := range filtered {
				selection.decisions.Withhold(meta.Name, modelcall.ToolCloseout)
			}
			filtered = workerProseToolMetas(filtered, sess)
			var names []string
			for _, meta := range filtered {
				names = append(names, meta.Name)
			}
			plan = toolsurface.Compile(names, nil)
		}
		out.Metas, out.Plan = trimPromptToolMetas(filtered), plan
		for i, meta := range filtered {
			selection.offer(meta, out.Metas[i], "", nil, unprojected)
		}
		out.DeferredSchemas = deferredToolSchemas(plan, "", all, nil, false, nil)
		workerReadOnly := sess == nil || sess.Mode != api.SessionModeAgent || (st != nil && st.roundReadOnly)
		writeAllowed := !workerReadOnly && l.hasTurnScratchWriteAuthority(listCtx, sess, profileID)
		applySaveAsProjection(&out, sess, frame, l.turnProgramTable(ctx, sess, profileID, ""), workerReadOnly, writeAllowed)
		return out, nil
	}
	profile := surface.TurnProfile{SurfaceID: surfaceID}
	rootCount := l.projectRootCount(ctx, sess)
	plan, err := surface.CompileToolPlan(profile, rootCount)
	if err != nil {
		return out, fmt.Errorf("compile coordinator tool surface %q: %w", surfaceID, err)
	}
	taskAllowlist := taskSpawnAllowlistForTurn(frame)
	ask := sess != nil && sess.Mode == api.SessionModeAsk
	if ask {
		taskAllowlist = readOnlySpawnAllowlist(taskAllowlist)
		plan = addAskWorkflowTools(plan, frame.RunContext, rootCount)
	}
	floor := plan
	openWorld := plan.Immediate("request_tools")
	mcpPlan := tools.PlanMCPTools(all, activated)
	workerAff := l.derivedWorkerAffordances(ctx, sess, history)
	plan = l.compileRuntimeToolPlanForSurface(ctx, selection, plan, surfaceID, frame.RunContext, all, activated, mcpPlan, openWorld, sess, workerAff.Tools...)
	plan = filterToolPlanForRootCount(plan, rootCount)
	if ask {
		plan = clampAskMode(plan, all)
		if frame.RunContext.RunID == "" {
			plan = plan.Without("ask_user", toolcontract.ToolUpdateProgress)
		}
		all = ProjectAskToolMetas(all)
	}
	selection.withhold(plan, all)
	plan = filterToolPlanForPermitted(plan, all, taskAllowlist, selection.decisions)
	verdict := phaseVerdictSchema(frame)
	out.Metas, out.Plan = l.orderOffered(sess, trimCoordinatorToolMetasForPlan(selection, plan, surfaceID, all, unprojected, taskAllowlist, verdict), floor), plan
	out.DeferredSchemas = deferredToolSchemas(plan, surfaceID, all, taskAllowlist, true, verdict)
	out.WorkerRoster = tools.TurnWorkerRoster{
		Known:      workerAff.Roster.Known,
		Unreadable: workerAff.Roster.Unreadable,
		Rounds:     maps.Clone(workerAff.Roster.Rounds),
	}
	coordReadOnly := ask || sess == nil || sess.Mode != api.SessionModeAgent || (st != nil && st.roundReadOnly)
	writeAllowed := !coordReadOnly && l.hasTurnScratchWriteAuthority(listCtx, sess, profileID)
	applySaveAsProjection(&out, sess, frame, l.turnProgramTable(ctx, sess, profileID, surfaceID), coordReadOnly, writeAllowed)
	return out, nil
}

func (l *promptContext) turnProgramTable(ctx context.Context, sess *api.Session, profileID, surfaceID string) *toolreach.ProgramTable {
	if l == nil || l.Deps.ProgramReach == nil {
		return nil
	}
	reachCtx := ctx
	if sess != nil && strings.TrimSpace(sess.ID) != "" {
		reachCtx = sandbox.WithSessionID(ctx, sess.ID)
	}
	return l.Deps.ProgramReach(reachCtx, profileID, surfaceID)
}

// deferredToolSchemas projects the provider schemas of the plan's deferred
// tools as a load would offer them.
func deferredToolSchemas(plan toolsurface.Plan, surfaceID string, all []tools.ToolMeta, taskAllowlist []string, coordinator bool, verdict map[string]any) map[string]map[string]any {
	if len(plan.DeferredNames()) == 0 {
		return nil
	}
	out := make(map[string]map[string]any)
	for _, meta := range all {
		if !plan.Deferred(meta.Name) {
			continue
		}
		var proj tools.ToolMeta
		if coordinator {
			proj, _, _ = projectCoordinatorOffer(plan, surfaceID, meta, taskAllowlist, verdict)
		} else {
			proj = tools.ProjectProviderToolMeta(meta)
		}
		if proj.ArgsSchema != nil {
			out[meta.Name] = jsonvalue.CloneMap(proj.ArgsSchema)
		}
	}
	return out
}

func filterToolPlanForRootCount(plan toolsurface.Plan, rootCount int) toolsurface.Plan {
	if rootCount != 0 {
		return plan
	}
	for _, name := range plan.AddressableNames() {
		if toolscope.RequiresProjectRoots(name) {
			plan = plan.Without(name)
		}
	}
	return plan
}

// filterToolPlanForPermitted reconciles the compiled plan with the policy-filtered
// metas and spawn allowlist so provider schemas, procedure flags, discovery,
// and execution admission all read one final plan.
func filterToolPlanForPermitted(plan toolsurface.Plan, all []tools.ToolMeta, taskAllowlist []string, decisions modelcall.ToolSelection) toolsurface.Plan {
	permitted := make(map[string]bool, len(all))
	for _, meta := range all {
		permitted[meta.Name] = true
	}
	for _, name := range plan.AddressableNames() {
		if !permitted[name] {
			decisions.Withhold(name, modelcall.ToolExcluded)
			plan = plan.Without(name)
		}
	}
	if taskAllowlist != nil && len(taskAllowlist) == 0 {
		decisions.Withhold("task", modelcall.ToolSpawnScope)
		plan = plan.Without("task")
	}
	return plan
}

// phaseVerdictSchema is the submit_verdict call the active review phase
// accepts, or nil outside one.
func phaseVerdictSchema(frame inject.CoordinatorTurnFrame) map[string]any {
	if exit := frame.Runtime.PhaseExit; exit != nil {
		return exit.SubmitVerdictArgsSchema
	}
	return nil
}

// orderOffered orders a request's tools for the provider's cached tools
// prefix: on a first offer, the floor's tools by name precede joined tools by
// name; on subsequent offers, OfferOrder preserves the relative order of all
// surviving tools across floor/joined promotion, demotion, additions, and
// withdrawals.
func (l *promptContext) orderOffered(sess *api.Session, metas []tools.ToolMeta, floor toolsurface.Plan) []tools.ToolMeta {
	var floorNames, joined []string
	byName := make(map[string]tools.ToolMeta, len(metas))
	for _, meta := range metas {
		byName[meta.Name] = meta
		if floor.Immediate(meta.Name) {
			floorNames = append(floorNames, meta.Name)
		} else {
			joined = append(joined, meta.Name)
		}
	}
	slices.Sort(floorNames)
	slices.Sort(joined)
	ordered := slices.Concat(floorNames, joined)
	if l != nil && l.Deps.OfferOrder != nil && sess != nil {
		ordered = l.Deps.OfferOrder(sess.ID, ordered)
	}
	out := make([]tools.ToolMeta, 0, len(metas))
	for _, name := range ordered {
		out = append(out, byName[name])
	}
	return out
}

func (l *promptContext) compileRuntimeToolPlanForSurface(
	ctx context.Context,
	selection offerSelection,
	plan toolsurface.Plan,
	surfaceID string,
	runCtx api.CoordinatorRunContext,
	metas []tools.ToolMeta,
	activated map[string]bool,
	mcpPlan tools.MCPToolPlan,
	openWorld bool,
	sess *api.Session,
	derivedWorkerTools ...string,
) toolsurface.Plan {
	if strings.TrimSpace(runCtx.AdvanceWhenGateMet) == string(api.AdvanceWhenGateMetCoordinator) {
		plan = selection.promote(plan, modelcall.ToolWorkflow, "workflow_advance")
	}
	if !l.webSearchEnabled() {
		plan = plan.Without(webresearch.SearchToolName, webresearch.FetchURLToolName)
	}
	resources := l.liveResources(ctx, sess)
	nonWatchResources := resources
	nonWatchResources.Watches = false
	plan = selection.promote(plan, modelcall.ToolResource, toolcontract.Implied(nonWatchResources)...)
	if resources.Watches && surface.AllowsWatchManagement(surfaceID) {
		plan = selection.promote(plan, modelcall.ToolResource, "watch_control")
		if plan.Addressable("wait") {
			plan = selection.promote(plan, modelcall.ToolResource, "wait")
		}
	}
	permitted := make(map[string]bool, len(metas))
	for _, meta := range metas {
		permitted[meta.Name] = true
	}
	for _, name := range derivedWorkerTools {
		if plan.Addressable(name) && permitted[name] {
			plan = selection.promote(plan, modelcall.ToolWorkers, name)
		}
	}
	for name := range activated {
		if (plan.Addressable(name) || !toolcontract.IsCatalog(name)) && permitted[name] {
			plan = selection.promote(plan, modelcall.ToolActivation, name)
		}
	}
	if !openWorld {
		return plan
	}
	for _, meta := range metas {
		if !meta.IsMCP() || plan.Addressable(meta.Name) {
			continue
		}
		if mcpPlan.Eager(meta.Name) {
			plan = selection.promote(plan, modelcall.ToolBinding, meta.Name)
		} else {
			plan = plan.Defer(meta.Name)
		}
	}
	return plan
}

// Resolve enabled providers and loading modes from one project catalog.
func (l *promptContext) resolveMCPMetas(ctx context.Context, sess *api.Session, metas []tools.ToolMeta) []tools.ToolMeta {
	ask := sess != nil && sess.Mode == api.SessionModeAsk
	var modes map[string]bool
	if l.Deps.MCPAlwaysLoad != nil {
		modes = l.Deps.MCPAlwaysLoad(ctx, sess)
	}
	out := make([]tools.ToolMeta, 0, len(metas))
	for _, meta := range metas {
		if meta.IsMCP() {
			if _, known := meta.BindingIdentity(); !known {
				continue
			}
			if always, enabled := modes[meta.SourceID]; enabled {
				meta.AlwaysLoad = always
			} else if ask {
				continue
			}
		}
		out = append(out, meta)
	}
	return out
}

// trimPromptToolMetas applies the provider-safe schema projection.
func trimPromptToolMetas(metas []tools.ToolMeta) []tools.ToolMeta {
	out := make([]tools.ToolMeta, len(metas))
	for i, meta := range metas {
		out[i] = tools.ProjectProviderToolMeta(meta)
	}
	return out
}

func (l *promptContext) liveResources(ctx context.Context, sess *api.Session) toolcontract.ResourcePresence {
	if l == nil || l.Deps.LiveResources == nil || sess == nil {
		return toolcontract.ResourcePresence{}
	}
	return l.Deps.LiveResources(ctx, sess.ID)
}

func (l *promptContext) derivedWorkerAffordances(ctx context.Context, sess *api.Session, history []api.Message) WorkerToolAffordances {
	if l == nil || l.Deps.WorkerAffordances == nil || sess == nil || sess.IsWorkerChild() {
		return WorkerToolAffordances{}
	}
	return l.Deps.WorkerAffordances(ctx, sess, history)
}

// taskSpawnAllowlistForTurn returns nil for no roster and empty for no agents.
func taskSpawnAllowlistForTurn(frame inject.CoordinatorTurnFrame) []string {
	if frame.Roster == nil {
		return nil
	}
	if frame.Roster.Effective == nil {
		return []string{}
	}
	return frame.Roster.Effective
}

func (l *promptContext) projectRootCount(ctx context.Context, sess *api.Session) int {
	if l != nil && l.Deps.ProjectRootCount != nil && sess != nil {
		return l.Deps.ProjectRootCount(ctx, sess)
	}
	if sess != nil && strings.TrimSpace(sess.WorkspacePath) != "" {
		return 1
	}
	return 0
}

func (l *promptContext) activeDeferredTools(sess *api.Session) map[string]bool {
	if l == nil || l.Deps.LoadedTools == nil || sess == nil {
		return nil
	}
	return l.Deps.LoadedTools(sess.ID)
}

func (l *promptContext) requiredDeferredTools(sess *api.Session) map[string]bool {
	if l == nil || l.Deps.RequiredLoadedTools == nil || sess == nil {
		return nil
	}
	return l.Deps.RequiredLoadedTools(sess.ID)
}

func (l *promptContext) resolveTurnProfile(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	frame inject.CoordinatorTurnFrame,
) (surface.TurnProfile, surface.ImplementSessionState) {
	var implState surface.ImplementSessionState
	if frame.SessionState != nil {
		implState = *frame.SessionState
	} else {
		implState = l.implementSessionState(ctx, sess)
	}
	return surface.ResolveTurnProfile(frame.RunContext, sess, history, implState), implState
}

func (l *promptContext) implementSessionState(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if l == nil || l.Deps.ImplementSessionState == nil || sess == nil {
		return surface.ImplementSessionState{}
	}
	return l.Deps.ImplementSessionState(ctx, sess)
}

func (l *promptContext) orchestrateSessionState(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
	if l == nil || sess == nil {
		return surface.ImplementSessionState{}
	}
	if l.Deps.OrchestrateCounts != nil {
		return l.Deps.OrchestrateCounts(ctx, sess)
	}
	return l.implementSessionState(ctx, sess)
}

func projectCoordinatorCommandProgress(meta tools.ToolMeta, plan toolsurface.Plan) tools.ToolMeta {
	if !plan.Immediate(toolcontract.ToolUpdateProgress) {
		meta.ArgsSchema = toolschema.NarrowToolSchema(meta.Name, meta.ArgsSchema, toolschema.ProjectOptions{
			CommandHideProgress: true,
		})
	}
	return meta
}

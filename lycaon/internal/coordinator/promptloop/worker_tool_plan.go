package promptloop

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

// compileWorkerToolPlan starts from profile-filtered capabilities, never the coordinator roster.
func (l *promptContext) compileWorkerToolPlan(ctx context.Context, sess *api.Session, metas []tools.ToolMeta, activated map[string]bool) toolsurface.Plan {
	mcp := l.mcpToolPlan(ctx, sess, metas, activated)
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
	plan := toolsurface.Compile(immediate, deferred)
	for name := range activated {
		if plan.Addressable(name) {
			plan = plan.Promote(name)
		}
	}
	for _, name := range toolcontract.Implied(l.liveResources(ctx, sess)) {
		if plan.Addressable(name) {
			plan = plan.Promote(name)
		}
	}
	return plan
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

func unofferedToolCode(_, _ string) string {
	return "TOOL_NOT_OFFERED"
}

func offSurfaceCode(toolName, _ string) string {
	if toolcontract.MutatesContent(toolName) {
		return "COORDINATOR_ORCHESTRATE_WRITE_DENIED"
	}
	return "COORDINATOR_TOOL_DENIED"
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
	listCtx := ctx
	if surfaceID != "" {
		listCtx = toolpolicy.WithCoordinatorSurface(ctx, surfaceID)
	}
	all := l.Deps.Policy.ListForPrompt(listCtx, sess, profileID)
	if frame.Machine.Compiled() {
		all = tools.HideSkillsReadWhenEmpty(all, frame.Machine.SkillCount)
	}
	if !isCoordinator || profileID != prompts.CoordinatorProfileID {
		all = l.askEnabledMCPMetas(ctx, sess, all)
		if l.Deps.ReconcileStandingTools != nil {
			l.Deps.ReconcileStandingTools(ctx, sess, all)
		}
		activated := l.activeDeferredTools(sess)
		plan := l.compileWorkerToolPlan(ctx, sess, all, activated)
		if sess != nil && sess.Mode == api.SessionModeAsk {
			plan = clampAskMode(plan, all)
		}
		filtered := make([]tools.ToolMeta, 0, len(all))
		for _, meta := range all {
			if plan.Immediate(meta.Name) {
				filtered = append(filtered, meta)
			}
		}
		if st != nil && st.proseTurn(sess, iterIndex, maxIter) {
			filtered = workerProseToolMetas(filtered, sess)
			var names []string
			for _, meta := range filtered {
				names = append(names, meta.Name)
			}
			plan = toolsurface.Compile(names, nil)
		}
		out.Metas, out.Plan = trimPromptToolMetas(filtered), plan
		out.DeferredSchemas = deferredToolSchemas(plan, all, nil, false, nil)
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
	openWorld := plan.Immediate("request_tools")
	if l.Deps.ReconcileStandingTools != nil {
		policyPermitted := l.askEnabledMCPMetas(ctx, sess, all)
		l.Deps.ReconcileStandingTools(ctx, sess, policyPermitted)
	}
	activated := l.activeDeferredTools(sess)
	all = l.appendActivatedOpenWorldMetas(all, activated)
	// When standing reconciliation is wired (production policy engine),
	// Policy.ListForPrompt is authoritative for permitted MCP tools; do not
	// re-inject policy-revoked still-registered MCP tools from the raw registry.
	if openWorld && l.Deps.ReconcileStandingTools == nil {
		all = appendMissingMetas(all, l.liveMCPMetas())
	}
	all = l.askEnabledMCPMetas(ctx, sess, all)
	mcpPlan := l.mcpToolPlan(ctx, sess, all, activated)
	workerAff := l.derivedWorkerAffordances(ctx, sess, history)
	plan = l.compileRuntimeToolPlanForSurface(ctx, plan, surfaceID, frame.RunContext, all, activated, mcpPlan, openWorld, sess, workerAff.Tools...)
	plan = filterToolPlanForRootCount(plan, rootCount)
	if ask {
		plan = clampAskMode(plan, all)
		if frame.RunContext.RunID == "" {
			plan = plan.Without("ask_user", progress.AuthoringToolID)
		}
		all = ProjectAskToolMetas(all)
	}
	plan = filterToolPlanForPermitted(plan, all, taskAllowlist)
	verdict := phaseVerdictSchema(frame)
	out.Metas, out.Plan = trimCoordinatorToolMetasForPlan(plan, all, taskAllowlist, verdict), plan
	out.DeferredSchemas = deferredToolSchemas(plan, all, taskAllowlist, true, verdict)
	out.WorkerRoster = tools.TurnWorkerRoster{
		Known:      workerAff.Roster.Known,
		Unreadable: workerAff.Roster.Unreadable,
		Rounds:     maps.Clone(workerAff.Roster.Rounds),
	}
	return out, nil
}

// deferredToolSchemas projects the provider schemas of the plan's deferred
// tools as a load would offer them.
func deferredToolSchemas(plan toolsurface.Plan, all []tools.ToolMeta, taskAllowlist []string, coordinator bool, verdict map[string]any) map[string]map[string]any {
	if len(plan.DeferredNames()) == 0 {
		return nil
	}
	out := make(map[string]map[string]any)
	for _, meta := range all {
		if !plan.Deferred(meta.Name) {
			continue
		}
		if meta.Name == "submit_verdict" && verdict != nil {
			meta.ArgsSchema = verdict
		}
		proj := tools.ProjectProviderToolMeta(meta)
		if coordinator {
			switch meta.Name {
			case "task":
				if taskAllowlist != nil && len(taskAllowlist) == 0 {
					continue
				}
				proj = guard.ApplySpawnAllowlistSchema(proj, taskAllowlist)
			case "instruct_worker":
				proj = guard.ApplySpawnAllowlistSchema(proj, taskAllowlist)
			case "command":
				proj = projectCoordinatorCommandProgress(proj, plan)
			}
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
func filterToolPlanForPermitted(plan toolsurface.Plan, all []tools.ToolMeta, taskAllowlist []string) toolsurface.Plan {
	permitted := make(map[string]bool, len(all))
	for _, meta := range all {
		permitted[meta.Name] = true
	}
	for _, name := range plan.AddressableNames() {
		if !permitted[name] {
			plan = plan.Without(name)
		}
	}
	if taskAllowlist != nil && len(taskAllowlist) == 0 {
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

// Project the plan's callable tools and phase-specific verdict guidance.
func trimCoordinatorToolMetasForPlan(plan toolsurface.Plan, all []tools.ToolMeta, taskAllowlist []string, verdictSchema map[string]any) []tools.ToolMeta {
	out := make([]tools.ToolMeta, 0, len(all))
	for _, meta := range all {
		if !plan.Immediate(meta.Name) {
			continue
		}
		if meta.Name == "submit_verdict" && verdictSchema != nil {
			meta.ArgsSchema = verdictSchema
		}
		outMeta := tools.ProjectProviderToolMeta(meta)
		switch meta.Name {
		case "task":
			if taskAllowlist != nil && len(taskAllowlist) == 0 {
				continue
			}
			outMeta = guard.ApplySpawnAllowlistSchema(outMeta, taskAllowlist)
		case "instruct_worker":
			outMeta = guard.ApplySpawnAllowlistSchema(outMeta, taskAllowlist)
		case "command":
			outMeta = projectCoordinatorCommandProgress(outMeta, plan)
		}
		out = append(out, outMeta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (l *promptContext) compileRuntimeToolPlanForSurface(
	ctx context.Context,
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
	if strings.TrimSpace(runCtx.AdvanceWhenGateMet) == "coordinator" {
		plan = plan.Promote("workflow_advance")
	}
	if !l.webSearchEnabled() {
		plan = plan.Without(webresearch.SearchToolName, webresearch.FetchURLToolName)
	}
	resources := l.liveResources(ctx, sess)
	nonWatchResources := resources
	nonWatchResources.Watches = false
	plan = plan.Promote(toolcontract.Implied(nonWatchResources)...)
	if resources.Watches && surface.AllowsWatchManagement(surfaceID) {
		plan = plan.Promote("watch_control")
		if plan.Addressable("wait") {
			plan = plan.Promote("wait")
		}
	}
	permitted := make(map[string]bool, len(metas))
	for _, meta := range metas {
		permitted[meta.Name] = true
	}
	allowedByPolicy := func(name string) bool {
		return len(permitted) == 0 || permitted[name]
	}
	for _, name := range derivedWorkerTools {
		if plan.Addressable(name) && allowedByPolicy(name) {
			plan = plan.Promote(name)
		}
	}
	for name := range activated {
		if (plan.Addressable(name) || !toolcontract.IsCatalog(name)) && allowedByPolicy(name) {
			plan = plan.Promote(name)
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
			plan = plan.Promote(meta.Name)
		} else {
			plan = plan.Defer(meta.Name)
		}
	}
	return plan
}

func (l *promptContext) mcpToolPlan(ctx context.Context, sess *api.Session, metas []tools.ToolMeta, activated map[string]bool) tools.MCPToolPlan {
	if l != nil && l.Deps.MCPAlwaysLoad != nil {
		modes := l.Deps.MCPAlwaysLoad(ctx, sess)
		resolved := make([]tools.ToolMeta, len(metas))
		copy(resolved, metas)
		for i := range resolved {
			if resolved[i].IsMCP() && strings.TrimSpace(resolved[i].SourceID) != "" {
				if always, ok := modes[resolved[i].SourceID]; ok {
					resolved[i].AlwaysLoad = always
				}
			}
		}
		metas = resolved
	}
	return tools.PlanMCPTools(metas, activated)
}

// appendActivatedOpenWorldMetas adds activated non-catalog tools that ListForPrompt omitted.
func (l *promptContext) appendActivatedOpenWorldMetas(all []tools.ToolMeta, activated map[string]bool) []tools.ToolMeta {
	if l == nil || l.Deps.Tools == nil || len(activated) == 0 {
		return all
	}
	have := make(map[string]bool, len(all))
	for _, meta := range all {
		have[meta.Name] = true
	}
	extras := make([]tools.ToolMeta, 0)
	for name := range activated {
		if have[name] || toolcontract.IsCatalog(name) {
			continue
		}
		def, ok := l.Deps.Tools.Definition(name)
		if !ok {
			continue
		}
		extras = append(extras, def.Meta)
	}
	return appendMissingMetas(all, extras)
}

func appendMissingMetas(all, extras []tools.ToolMeta) []tools.ToolMeta {
	if len(extras) == 0 {
		return all
	}
	have := make(map[string]bool, len(all))
	for _, meta := range all {
		have[meta.Name] = true
	}
	add := make([]tools.ToolMeta, 0)
	for _, meta := range extras {
		if have[meta.Name] || strings.TrimSpace(meta.Name) == "" {
			continue
		}
		have[meta.Name] = true
		add = append(add, meta)
	}
	if len(add) == 0 {
		return all
	}
	sort.Slice(add, func(i, j int) bool { return add[i].Name < add[j].Name })
	return append(all, add...)
}

// trimPromptToolMetas applies the provider-safe schema projection.
func trimPromptToolMetas(metas []tools.ToolMeta) []tools.ToolMeta {
	out := make([]tools.ToolMeta, len(metas))
	for i, meta := range metas {
		out[i] = tools.ProjectProviderToolMeta(meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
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

func (l *promptContext) liveMCPMetas() []tools.ToolMeta {
	if l == nil || l.Deps.Tools == nil {
		return nil
	}
	out := make([]tools.ToolMeta, 0)
	for _, meta := range l.Deps.Tools.List() {
		if meta.IsMCP() {
			out = append(out, meta)
		}
	}
	return out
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

// ProposeSpeculativeTools submits mid-turn speculative tool additions through
// the wired standing-surface authority (Decision 003).
func (l *PromptLoop) ProposeSpeculativeTools(ctx context.Context, sess *api.Session, proposed map[string]float64) (applied, deferred []string) {
	if l == nil || l.Context == nil || l.Context.Deps.ProposeSpeculativeTools == nil || sess == nil || len(proposed) == 0 {
		return nil, nil
	}
	return l.Context.Deps.ProposeSpeculativeTools(ctx, sess, proposed)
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
	if !plan.Immediate(progress.AuthoringToolID) {
		meta.ArgsSchema = toolschema.NarrowToolSchema(meta.Name, meta.ArgsSchema, toolschema.ProjectOptions{
			CommandHideProgress: true,
		})
	}
	return meta
}

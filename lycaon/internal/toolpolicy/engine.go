package toolpolicy

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Engine answers whether a tool may appear in the LLM schema and whether it may run.
type Engine interface {
	ListForPrompt(ctx context.Context, sess *api.Session, profileID string) []tools.ToolMeta
	EvaluateInvoke(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error
}

// OperationVisibility reports whether a tool passes host visibility checks
// without emitting a synthetic tool.rejected occurrence.
type OperationVisibility interface {
	IsOperationVisible(ctx context.Context, sess *api.Session, toolName string) bool
}

// IsOperationVisible evaluates side-effect-free operation visibility on eng.
// Fails closed if eng is nil or does not implement OperationVisibility.
func IsOperationVisible(ctx context.Context, eng Engine, sess *api.Session, toolName string) bool {
	vis, ok := eng.(OperationVisibility)
	if !ok || vis == nil {
		return false
	}
	return vis.IsOperationVisible(ctx, sess, toolName)
}

// ScratchWriteAuthority evaluates whether a profile and optional coordinator
// surface admit scratch writes under both profile/surface policy and session
// rules.
type ScratchWriteAuthority interface {
	IsScratchWriteAllowed(ctx context.Context, sess *api.Session, profileID string) bool
}

// IsScratchWriteAllowed resolves whether sess and profileID (with any
// coordinator surface carried on ctx) are authorized to write session scratch
// exports. Fails closed (returns false) when eng is nil or does not implement
// ScratchWriteAuthority.
func IsScratchWriteAllowed(ctx context.Context, eng Engine, sess *api.Session, profileID string) bool {
	auth, ok := eng.(ScratchWriteAuthority)
	if !ok || auth == nil {
		return false
	}
	return auth.IsScratchWriteAllowed(ctx, sess, profileID)
}

// NativeOperationRuleEvaluator evaluates project rules for a reached native effect operation.
type NativeOperationRuleEvaluator interface {
	EvaluateNativeOperation(ctx context.Context, sess *api.Session, bound toolcontract.BoundOperation, args map[string]any) error
}

// ReachedEffectRuleEvaluator evaluates project rules for a reached host effect
// (such as a direct or embedded Portable Python workspace write) using its
// initiating tool, target path, and declared effect classes.
type ReachedEffectRuleEvaluator interface {
	EvaluateReachedEffect(ctx context.Context, sess *api.Session, effect toolcontract.ReachedEffect) error
}

type launchWriteRuler interface {
	launchWriteRules(ctx context.Context, sess *api.Session, initiatingTool string) confine.WriteRules
}

// LaunchWriteRules is what the project's rules keep a program that
// initiatingTool only starts from changing. It records no rejection. An engine
// that cannot answer lets the program change nothing.
func LaunchWriteRules(ctx context.Context, eng Engine, sess *api.Session, initiatingTool string) confine.WriteRules {
	ruler, ok := eng.(launchWriteRuler)
	if !ok {
		return confine.WriteRules{Folders: policycode.PolicyContextUnavailable.String()}
	}
	return ruler.launchWriteRules(ctx, sess, initiatingTool)
}

type projectRuleEvaluator interface {
	EvaluateProjectOverlay(ctx context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error)
}

// RuleEvaluator evaluates scaffold rules before tool execution.
type RuleEvaluator interface {
	Evaluate(ctx context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error)
}

// PreInvokeGuard runs coordinator/profile guards before posture rules (optional).
type PreInvokeGuard func(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error

// EngineDeps wires prompt and invocation policy.
type EngineDeps struct {
	PythonSource     func(context.Context, *api.Session) toolcontract.PythonSource
	ToolLister       tools.ToolProfileLister
	Rules            RuleEvaluator
	Workflows        WorkflowSource
	Postures         func(context.Context, *api.Session) (PostureRegistry, error)
	ToolAccess       func(context.Context, *api.Session) sandbox.ToolAccess
	RejectFormatter  *guidance.ToolRejectFormatter
	BlockPlane       *toolfeedback.BlockPlane
	PreInvoke        PreInvokeGuard
	ProjectRootCount func(context.Context, *api.Session) int
	ProjectChat      func(context.Context, *api.Session) bool
	OverlayRootPaths func(context.Context, *api.Session) []string
	WorkspaceRoots   func(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

type engine struct {
	deps EngineDeps
}

// NewEngine constructs the prompt-path tool policy engine.
func NewEngine(deps EngineDeps) Engine {
	return &engine{deps: deps}
}

func (e *engine) ListForPrompt(ctx context.Context, sess *api.Session, profileID string) []tools.ToolMeta {
	if e == nil || e.deps.ToolLister == nil {
		return nil
	}
	if sess != nil && strings.TrimSpace(sess.ID) != "" {
		ctx = sandbox.WithSessionID(ctx, sess.ID)
	}
	var pythonSource toolcontract.PythonSource
	if sess.IsWorkerChild() && e.deps.PythonSource != nil {
		pythonSource = e.deps.PythonSource(ctx, sess)
	}
	filter := platform.ToolFilter{ProfileID: profileID, SurfaceID: coordinatorSurfaceFromContext(ctx), PythonSession: toolcontract.SessionPythonSource(sess, pythonSource)}
	if e.deps.ToolAccess != nil {
		filter.ToolAccess = e.deps.ToolAccess(ctx, sess)
	}
	if roots, ok := coordinatorTurnFrameProjectRootCount(ctx); ok {
		filter.ProjectRootCount = roots
		filter.Rootless = roots == 0
	} else if e.deps.ProjectRootCount != nil && sess != nil {
		filter.ProjectRootCount = e.deps.ProjectRootCount(ctx, sess)
		filter.Rootless = filter.ProjectRootCount == 0
	}
	if profileID != toolcontract.CoordinatorProfileID {
		filter.OmitStandingDraft = true
	} else if e.deps.ProjectChat != nil && sess != nil {
		filter.OmitStandingDraft = !e.deps.ProjectChat(ctx, sess)
	} else if sess != nil && strings.TrimSpace(sess.ProjectID) == "" {
		filter.OmitStandingDraft = true
	}
	base := tools.ListToolsForProfile(ctx, e.deps.ToolLister, filter)
	workerChild := sess.IsWorkerChild()
	out := make([]tools.ToolMeta, 0, len(base))
	facts := sync.OnceValues(func() (policyFacts, error) { return capturePolicyFacts(ctx, e.deps, sess) })
	for _, meta := range base {
		if sess != nil && sess.Mode == api.SessionModeAsk && !tools.AllowedInAsk(meta) {
			continue
		}
		// A profile grants capability; only the session says which shape is running.
		if !toolcontract.AdmitsSession(meta.Name, workerChild) {
			continue
		}
		// Empty-args EvaluateInvoke hides tools that require arguments.
		if meta.Deferred || meta.IsMCP() {
			out = append(out, meta)
			continue
		}
		_, outcome, err := e.checkInvocation(ctx, sess, meta.Name, nil, facts)
		if err != nil || (outcome != nil && !outcome.Allowed) {
			continue
		}
		out = append(out, meta)
	}
	return out
}

func (e *engine) EvaluateInvoke(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error {
	evalCtx, outcome, err := e.checkInvocation(ctx, sess, toolName, args, func() (policyFacts, error) { return capturePolicyFacts(ctx, e.deps, sess) })
	if err != nil {
		return err
	}
	if outcome != nil && !outcome.Allowed {
		return e.rejectRuleOutcome(ctx, sess, toolName, args, evalCtx, *outcome)
	}
	return nil
}

func (e *engine) EvaluateNativeOperation(ctx context.Context, sess *api.Session, bound toolcontract.BoundOperation, args map[string]any) error {
	if e == nil || sess == nil || e.deps.Rules == nil {
		return nil
	}
	projectRules, ok := e.deps.Rules.(projectRuleEvaluator)
	if !ok {
		return nil
	}
	facts, err := capturePolicyFacts(ctx, e.deps, sess)
	if err != nil {
		return err
	}
	evalCtx := facts.forNativeOperation(sess, bound, args)
	outcome, err := projectRules.EvaluateProjectOverlay(ctx, evalCtx)
	if err != nil {
		if errors.Is(err, settingsoverlay.ErrFormatInvalid) && isOverlayRemediationWrite(ctx, e.deps, sess, evalCtx, evalCtx.ToolName, args) {
			return nil
		}
		return err
	}
	if outcome != nil && !outcome.Allowed {
		return e.rejectRuleOutcome(ctx, sess, evalCtx.ToolName, args, evalCtx, *outcome)
	}
	return nil
}

func (e *engine) EvaluateReachedEffect(ctx context.Context, sess *api.Session, effect toolcontract.ReachedEffect) error {
	evalCtx, outcome, err := e.reachedEffectOutcome(ctx, sess, effect)
	if err != nil {
		if errors.Is(err, settingsoverlay.ErrFormatInvalid) && isOverlayRemediationWrite(ctx, e.deps, sess, evalCtx, evalCtx.ToolName, evalCtx.ToolArgs) {
			return nil
		}
		return err
	}
	if outcome != nil && !outcome.Allowed {
		return e.rejectRuleOutcome(ctx, sess, evalCtx.ToolName, evalCtx.ToolArgs, evalCtx, *outcome)
	}
	return nil
}

func (e *engine) reachedEffectOutcome(ctx context.Context, sess *api.Session, effect toolcontract.ReachedEffect) (rules.EvalContext, *rules.RuleOutcome, error) {
	if e == nil || sess == nil || e.deps.Rules == nil {
		return rules.EvalContext{}, nil, nil
	}
	projectRules, ok := e.deps.Rules.(projectRuleEvaluator)
	if !ok {
		return rules.EvalContext{}, nil, nil
	}
	facts, err := capturePolicyFacts(ctx, e.deps, sess)
	if err != nil {
		return rules.EvalContext{}, nil, err
	}
	evalCtx := facts.forReachedEffect(sess, effect)
	outcome, err := projectRules.EvaluateProjectOverlay(ctx, evalCtx)
	return evalCtx, outcome, err
}

func (e *engine) launchWriteRules(ctx context.Context, sess *api.Session, initiatingTool string) confine.WriteRules {
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return confine.WriteRules{Folders: err.Error()}
	}
	if _, ok := e.deps.Rules.(projectRuleEvaluator); !ok && e.deps.Rules != nil {
		return confine.WriteRules{Folders: policycode.PolicyContextUnavailable.String()}
	}
	_, outcome, err := e.reachedEffectOutcome(ctx, sess, toolcontract.ReachedEffect{InitiatingTool: initiatingTool, Effects: mutation})
	return rules.LaunchWriteRulesOf(outcome, err)
}

func (e *engine) IsOperationVisible(ctx context.Context, sess *api.Session, toolName string) bool {
	if e == nil || sess == nil {
		return false
	}
	_, outcome, err := e.checkInvocation(ctx, sess, toolName, nil, func() (policyFacts, error) {
		return capturePolicyFacts(ctx, e.deps, sess)
	})
	return err == nil && (outcome == nil || outcome.Allowed)
}

// IsScratchWriteAllowed checks both profile/surface scratch write authority
// (command mutation effect AND no explicit write denial) and session-level
// operation visibility. Fails closed on missing lister or unresolved policy.
func (e *engine) IsScratchWriteAllowed(ctx context.Context, sess *api.Session, profileID string) bool {
	if e == nil || sess == nil || sess.Mode != api.SessionModeAgent || e.deps.ToolLister == nil || strings.TrimSpace(profileID) == "" {
		return false
	}
	if strings.TrimSpace(sess.ID) != "" {
		ctx = sandbox.WithSessionID(ctx, sess.ID)
	}
	source, ok := e.deps.ToolLister.(interface {
		ProfileScratchWriteAllowed(context.Context, platform.ToolFilter) bool
	})
	if !ok {
		return false
	}
	filter := platform.ToolFilter{
		ProfileID: profileID,
		SurfaceID: coordinatorSurfaceFromContext(ctx),
	}
	if !source.ProfileScratchWriteAllowed(ctx, filter) {
		return false
	}
	return e.IsOperationVisible(ctx, sess, "write")
}

// Listing asks the same host requirements without inventing a tool.rejected occurrence.
func (e *engine) checkInvocation(ctx context.Context, sess *api.Session, tool string, args map[string]any, capture func() (policyFacts, error)) (rules.EvalContext, *rules.RuleOutcome, error) {
	if e == nil || sess == nil {
		return rules.EvalContext{}, nil, nil
	}
	if err := e.evaluatePreInvoke(ctx, sess, tool, args); err != nil {
		return rules.EvalContext{}, nil, err
	}
	if e.deps.Rules == nil {
		return rules.EvalContext{}, nil, nil
	}
	facts, err := capture()
	if err != nil {
		return rules.EvalContext{}, nil, err
	}
	eval := facts.forTool(sess, tool, args)
	outcome, err := e.deps.Rules.Evaluate(ctx, eval)
	if err != nil && errors.Is(err, settingsoverlay.ErrFormatInvalid) && isOverlayRemediationWrite(ctx, e.deps, sess, eval, tool, args) {
		return eval, outcome, nil
	}
	return eval, outcome, err
}

// A turn can pin a different tool profile from the session's agent.
func refusalProfile(ctx context.Context, sess *api.Session) string {
	occurrence := curationctx.SessionFrom(ctx)
	if sess.ID != "" && occurrence.SessionID == sess.ID && occurrence.ProjectID == sess.ProjectID && occurrence.ParentSessionID == sess.ParentSessionID {
		if profile := strings.TrimSpace(occurrence.Agent); profile != "" {
			return profile
		}
	}
	if agent := strings.TrimSpace(sess.AgentType); agent != "" || sess.IsWorkerChild() {
		return agent
	}
	return toolcontract.CoordinatorProfileID
}

// Host workflow requirements are intrinsic refusals; OAR owns their selected copy.
func (e *engine) rejectRuleOutcome(ctx context.Context, sess *api.Session, tool string, args map[string]any, eval rules.EvalContext, outcome rules.RuleOutcome) error {
	tr := &toolrejection.ToolReject{Code: rejectCodeFor(outcome), FailureClass: api.FailureClassPolicyRejection, Data: map[string]any{
		"tool":                    tool,
		"reason":                  outcome.Message,
		"min_required":            outcome.MinRequired,
		"phase_required":          outcome.PhaseRequired,
		"phase_required_name":     outcome.PhaseRequiredName,
		"max_playbook":            outcome.MaxPlaybook,
		"next_action":             eval.PlanProgress.NextAction,
		"progress":                eval.PlanProgress.ProgressChecklist,
		"workflow_allowed_agents": append([]string{}, eval.AllowedAgents...),
	}}
	profile := refusalProfile(ctx, sess)
	err := e.deps.BlockPlane.RejectObservation(ctx, tool, profile, args, tr)
	if err == nil {
		err = toolrejection.RenderReject(tr, nil)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || strings.TrimSpace(outcome.PhaseRequired) == "" || e.deps.RejectFormatter == nil || refusal.Copy == nil {
		return err
	}
	block, renderErr := e.deps.RejectFormatter.FormatBlock(ctx, sess.ID, tool, rejectOutcomeView(outcome), eval.PlanProgress, refusal.Copy)
	if renderErr != nil {
		return err
	}
	refusal.Body = block
	return refusal
}

// rejectCodeFor is the code this refusal raises: the explicit reject code when
// the rule declared one, else the rule's own code.
func rejectCodeFor(outcome rules.RuleOutcome) policycode.Code {
	if code := outcome.RejectCode; !code.IsZero() {
		return code
	}
	return outcome.Code
}

func (e *engine) evaluatePreInvoke(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error {
	if e == nil || e.deps.PreInvoke == nil {
		return nil
	}
	return e.deps.PreInvoke(ctx, sess, toolName, args)
}

type rejectOutcomeView rules.RuleOutcome

func (v rejectOutcomeView) GetRejectCode() string    { return strings.TrimSpace(v.RejectCode.String()) }
func (v rejectOutcomeView) GetPhaseRequired() string { return strings.TrimSpace(v.PhaseRequired) }
func (v rejectOutcomeView) GetPhaseRequiredName() string {
	return strings.TrimSpace(v.PhaseRequiredName)
}
func (v rejectOutcomeView) GetMinRequired() string { return strings.TrimSpace(v.MinRequired) }
func (v rejectOutcomeView) GetMaxPlaybook() string { return strings.TrimSpace(v.MaxPlaybook) }

package toolpolicy

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/pathrule"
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
	ListForPrompt(ctx context.Context, sess *api.Session, profileID string) ([]tools.ToolMeta, error)
	EvaluateInvoke(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error
}

// ChangeRules answers which rule forbids a call to change the project's files.
// What a command or a program changes is known only when it does so, so a call
// that the rules let start can still be held at each change.
type ChangeRules interface {
	ForbidsChanges(ctx context.Context, sess *api.Session, toolName string, args map[string]any) (*tools.ProjectChangeRule, error)
}

// RuleEvaluator evaluates scaffold rules before tool execution.
type RuleEvaluator interface {
	Evaluate(ctx context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error)
}

// PreInvokeGuard runs coordinator/profile guards before posture rules (optional).
type PreInvokeGuard func(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error

// EngineDeps wires prompt and invocation policy.
type EngineDeps struct {
	ToolLister       tools.ToolProfileLister
	Rules            RuleEvaluator
	Workflows        WorkflowSource
	Postures         func(context.Context, *api.Session) (PostureRegistry, error)
	ToolAccess       func(context.Context, *api.Session) (sandbox.ToolAccess, error)
	RejectFormatter  *guidance.ToolRejectFormatter
	BlockPlane       *toolfeedback.BlockPlane
	PreInvoke        PreInvokeGuard
	ProjectRootCount func(context.Context, *api.Session) (int, error)
	ProjectChat      func(context.Context, *api.Session) (bool, error)
	OverlayRootPaths func(context.Context, *api.Session) ([]string, error)
	WorkspaceRoots   func(context.Context, *api.Session) ([]projectroot.RootRef, error)
}

type engine struct {
	deps EngineDeps
}

// NewEngine constructs the prompt-path tool policy engine.
func NewEngine(deps EngineDeps) Engine {
	return &engine{deps: deps}
}

// NewChangeRules constructs the same policy's answer for what a call changes.
func NewChangeRules(deps EngineDeps) ChangeRules {
	return &engine{deps: deps}
}

// ForbidsChanges judges the whole call once more as one that changes files, so
// a rule with further conditions keeps its meaning.
func (e *engine) ForbidsChanges(ctx context.Context, sess *api.Session, tool string, args map[string]any) (*tools.ProjectChangeRule, error) {
	if sess == nil || e.deps.Rules == nil {
		return nil, nil
	}
	facts, err := capturePolicyFacts(ctx, e.deps, sess)
	if err != nil {
		return nil, err
	}
	eval := facts.forTool(sess, tool, args)
	eval.ChangesFiles = true
	outcome, err := e.deps.Rules.Evaluate(ctx, eval)
	if err != nil || outcome == nil || outcome.Allowed || outcome.Project == nil {
		return nil, err
	}
	named := pathrule.Rule{Named: outcome.Project.Code, Message: outcome.Project.Message, File: outcome.Project.File}
	return &tools.ProjectChangeRule{Rule: named, Reject: ruleReject(tool, eval, *outcome)}, nil
}

type pythonSourceKey struct{}

// WithPythonSource gives a tool listing the workspace already observed for its reader.
func WithPythonSource(ctx context.Context, source toolcontract.PythonSource) context.Context {
	return context.WithValue(ctx, pythonSourceKey{}, source)
}

func (e *engine) ListForPrompt(ctx context.Context, sess *api.Session, profileID string) ([]tools.ToolMeta, error) {
	if e == nil || e.deps.ToolLister == nil {
		return nil, nil
	}
	if sess != nil && strings.TrimSpace(sess.ID) != "" {
		ctx = sandbox.WithSessionID(ctx, sess.ID)
	}
	pythonSource, _ := ctx.Value(pythonSourceKey{}).(toolcontract.PythonSource)
	filter := platform.ToolFilter{ProfileID: profileID, SurfaceID: coordinatorSurfaceFromContext(ctx), PythonSession: toolcontract.SessionPythonSource(sess, pythonSource)}
	if e.deps.ToolAccess != nil {
		access, err := e.deps.ToolAccess(ctx, sess)
		if err != nil {
			return nil, err
		}
		filter.ToolAccess = access
	}
	if roots, ok := coordinatorTurnFrameProjectRootCount(ctx); ok {
		filter.ProjectRootCount = roots
		filter.Rootless = roots == 0
	} else if e.deps.ProjectRootCount != nil && sess != nil {
		count, err := e.deps.ProjectRootCount(ctx, sess)
		if err != nil {
			return nil, err
		}
		filter.ProjectRootCount = count
		filter.Rootless = filter.ProjectRootCount == 0
	}
	if profileID != toolcontract.CoordinatorProfileID {
		filter.OmitStandingDraft = true
	} else if e.deps.ProjectChat != nil && sess != nil {
		belongs, err := e.deps.ProjectChat(ctx, sess)
		if err != nil {
			return nil, err
		}
		filter.OmitStandingDraft = !belongs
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
	return out, nil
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

// ruleReject is the typed refusal of a rule that holds for the call.
func ruleReject(tool string, eval rules.EvalContext, outcome rules.RuleOutcome) *toolrejection.ToolReject {
	reject := &toolrejection.ToolReject{Code: outcome.Code, FailureClass: api.FailureClassPolicyRejection, Data: map[string]any{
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
	if rule := outcome.Project; rule != nil {
		reject.Data["rule_category"], reject.Data["rule_pattern"] = "project", rule.Code
		reject.Data["rule_message"], reject.Data["rule_file"], reject.Data["rule_unread"] = rule.Message, rule.File, rule.Unread
	}
	return reject
}

// Host workflow requirements are intrinsic refusals; OAR owns their selected copy.
func (e *engine) rejectRuleOutcome(ctx context.Context, sess *api.Session, tool string, args map[string]any, eval rules.EvalContext, outcome rules.RuleOutcome) error {
	tr := ruleReject(tool, eval, outcome)
	profile := refusalProfile(ctx, sess)
	err := e.deps.BlockPlane.RejectObservation(ctx, tool, profile, args, tr)
	if err == nil {
		err = toolrejection.RenderReject(tr, nil)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || outcome.PhaseRequiredName == "" || e.deps.RejectFormatter == nil || refusal.Copy == nil {
		return err
	}
	block, renderErr := e.deps.RejectFormatter.FormatBlock(ctx, sess.ID, tool, outcome, eval.PlanProgress, refusal.Copy)
	if renderErr != nil {
		return err
	}
	refusal.Body = block
	return refusal
}

func (e *engine) evaluatePreInvoke(ctx context.Context, sess *api.Session, toolName string, args map[string]any) error {
	if e == nil || e.deps.PreInvoke == nil {
		return nil
	}
	return e.deps.PreInvoke(ctx, sess, toolName, args)
}

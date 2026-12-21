package toolpolicy

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/platform"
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
	if err != nil && errors.Is(err, settingsoverlay.ErrFormatInvalid) && isOverlayRemediationWrite(eval, tool, args) {
		return eval, outcome, nil
	}
	return eval, outcome, err
}

// isOverlayRemediationWrite admits a content write only when the resolved
// target path matches an exact format-gated overlay file under a bound project
// root, so the agent can repair an invalid format marker without bypassing
// rule evaluation for nested, outside, or unbound paths.
func isOverlayRemediationWrite(eval rules.EvalContext, tool string, args map[string]any) bool {
	if !toolcontract.MutatesContent(tool) {
		return false
	}
	rawPath, _ := args["path"].(string)
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return false
	}
	roots := boundOverlayRoots(eval)
	if len(roots) == 0 {
		return false
	}
	target, ok := resolveOverlayWriteTarget(eval.ProjectDir, rawPath)
	if !ok {
		return false
	}
	for _, root := range roots {
		resolvedRoot := canonicalOverlayPath(root)
		for _, name := range settingsoverlay.FormatGatedFiles() {
			want := filepath.Join(resolvedRoot, filepath.FromSlash(settingsoverlay.Rel(name)))
			if target == want {
				return true
			}
		}
	}
	return false
}

func boundOverlayRoots(eval rules.EvalContext) []string {
	candidates := eval.OverlayRootPaths
	if len(candidates) == 0 && strings.TrimSpace(eval.ProjectDir) != "" {
		candidates = []string{eval.ProjectDir}
	}
	roots := make([]string, 0, len(candidates))
	for _, root := range candidates {
		if trimmed := strings.TrimSpace(root); trimmed != "" {
			roots = append(roots, trimmed)
		}
	}
	return roots
}

func resolveOverlayWriteTarget(projectDir, rawPath string) (string, bool) {
	if filepath.IsAbs(rawPath) {
		return canonicalOverlayPath(rawPath), true
	}
	baseDir := strings.TrimSpace(projectDir)
	if baseDir == "" {
		return "", false
	}
	return canonicalOverlayPath(filepath.Join(baseDir, rawPath)), true
}

func canonicalOverlayPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	dir := filepath.Dir(clean)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(clean))
	}
	return clean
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

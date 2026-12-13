package toolprofiles

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// DefaultToolProfileID applies when no profile or agent is selected.
const DefaultToolProfileID = "implement"

// ProfilePolicyEngine evaluates tool access via sandbox tool profiles.
type ProfilePolicyEngine struct {
	boundary        sandbox.SandboxBoundary
	runtimeToolDeny func(toolName string) bool
}

// NewProfilePolicyEngine constructs a policy engine backed by sandbox profiles.
func NewProfilePolicyEngine(boundary sandbox.SandboxBoundary) *ProfilePolicyEngine {
	return &ProfilePolicyEngine{boundary: boundary}
}

// SetRuntimeToolDeny sets host-level tool exclusions.
func (p *ProfilePolicyEngine) SetRuntimeToolDeny(deny func(toolName string) bool) {
	if p == nil {
		return
	}
	p.runtimeToolDeny = deny
}

func (p *ProfilePolicyEngine) WaitConditions(profileID string) []string {
	if p == nil {
		return nil
	}
	if source, ok := p.boundary.(interface{ WaitConditions(string) []string }); ok {
		return source.WaitConditions(profileID)
	}
	return nil
}

func (p *ProfilePolicyEngine) WatchConditions(profileID string) []string {
	if p == nil {
		return nil
	}
	if source, ok := p.boundary.(interface{ WatchConditions(string) []string }); ok {
		return source.WatchConditions(profileID)
	}
	return nil
}

func (p *ProfilePolicyEngine) RecallViewPolicy(ctx context.Context, profileID string, viewOps map[string]string) sandbox.RecallViewPolicy {
	if p == nil {
		return sandbox.RecallViewPolicy{}
	}
	var pol sandbox.RecallViewPolicy
	if source, ok := p.boundary.(interface {
		RecallViewPolicy(context.Context, string, map[string]string) sandbox.RecallViewPolicy
	}); ok {
		pol = source.RecallViewPolicy(ctx, profileID, viewOps)
	}
	if denied, _ := p.runtimeDenied("recall"); denied {
		pol.RecallExplicitlyDenied = true
		pol.RecallAllowed = false
	}
	if pol.OperationDenies == nil {
		pol.OperationDenies = make(map[string]bool)
	}
	for _, op := range viewOps {
		if op == "" {
			continue
		}
		if denied, _ := p.runtimeDenied(op); denied {
			pol.OperationDenies[op] = true
			delete(pol.OperationGrants, op)
		}
	}
	return pol
}

// Evaluate checks whether a tool is allowed for the profile.
func (p *ProfilePolicyEngine) Evaluate(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	if denied, code := p.runtimeDenied(eval.ToolName); denied {
		return &platform.PolicyDecision{
			Blocked:     true,
			RejectCode:  code,
			RejectData:  map[string]any{"tool": eval.ToolName, "profile": eval.ProfileID},
			BlockReason: code,
		}, nil
	}
	profileID := eval.ProfileID
	if profileID == "" {
		profileID = DefaultToolProfileID
	}
	if eval.NativeOperation != nil {
		return p.evaluateNativeOperation(ctx, profileID, eval)
	}
	if eval.ToolName == "recall" {
		return p.evaluateRecallInvocation(ctx, profileID, eval)
	}
	if err := p.boundary.AssertToolAllowed(ctx, profileID, eval.ToolName, eval.ToolAccess); err != nil {
		reject := policyBlockObservation(eval)
		return &platform.PolicyDecision{ //nolint:nilerr // the profile refusal is the decision
			Blocked:     true,
			RejectCode:  reject.Code,
			RejectData:  reject.Data,
			BlockReason: reject.Code,
		}, nil
	}
	return &platform.PolicyDecision{
		Allowed:  true,
		Deferred: p.boundary.ToolDeferred(profileID, eval.ToolName, eval.ToolAccess),
	}, nil
}

// runtimeDenied reports a host-level exclusion and its reject code.
func (p *ProfilePolicyEngine) runtimeDenied(toolName string) (bool, string) {
	if p != nil && p.runtimeToolDeny != nil && p.runtimeToolDeny(toolName) {
		return true, "WEB_SEARCH_DISABLED"
	}
	return false, ""
}

func (p *ProfilePolicyEngine) evaluateRecallInvocation(ctx context.Context, profileID string, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	viewOps := sandbox.KnownRecallViewOperations()
	pol := p.RecallViewPolicy(ctx, profileID, viewOps)
	recallAllowed := p.boundary.AssertToolAllowed(ctx, profileID, "recall", eval.ToolAccess) == nil
	recallExplicitlyDenied := pol.RecallExplicitlyDenied || (pol.RecallAllowed && !recallAllowed)
	if recallExplicitlyDenied {
		reject := policyBlockObservation(eval)
		return &platform.PolicyDecision{
			Blocked:     true,
			RejectCode:  reject.Code,
			RejectData:  reject.Data,
			BlockReason: reject.Code,
		}, nil
	}
	authorized := make(map[string]bool)
	for view, op := range viewOps {
		if op != "" && pol.OperationDenies[op] {
			continue
		}
		if pol.ViewGrants[view] || (op != "" && pol.OperationGrants[op]) {
			authorized[view] = true
		}
	}
	genericAllowed := recallAllowed && pol.RecallAllowed
	if !genericAllowed && len(authorized) == 0 {
		reject := policyBlockObservation(eval)
		return &platform.PolicyDecision{
			Blocked:     true,
			RejectCode:  reject.Code,
			RejectData:  reject.Data,
			BlockReason: reject.Code,
		}, nil
	}
	if !genericAllowed {
		// Record-only recall surface: reject generic query/history/widen (including on schema loss or replay).
		view, ok := recordViewFromPolicyArgs(eval.ToolArgs)
		if !ok || (view != "help" && !authorized[view]) {
			reject := policyBlockObservation(eval)
			return &platform.PolicyDecision{
				Blocked:     true,
				RejectCode:  reject.Code,
				RejectData:  reject.Data,
				BlockReason: reject.Code,
			}, nil
		}
		return &platform.PolicyDecision{Allowed: true}, nil
	}
	if eval.ToolArgs != nil {
		if _, hasRecord := eval.ToolArgs["record"]; hasRecord {
			if view, ok := recordViewFromPolicyArgs(eval.ToolArgs); ok && view != "help" && !authorized[view] {
				reject := policyBlockObservation(eval)
				return &platform.PolicyDecision{
					Blocked:     true,
					RejectCode:  reject.Code,
					RejectData:  reject.Data,
					BlockReason: reject.Code,
				}, nil
			}
		}
	}
	return &platform.PolicyDecision{
		Allowed:  true,
		Deferred: p.boundary.ToolDeferred(profileID, eval.ToolName, eval.ToolAccess),
	}, nil
}

// runtimeDenied reports a host-level exclusion and its reject code.
func (p *ProfilePolicyEngine) runtimeDenied(toolName string) (bool, string) {
	if p != nil && p.runtimeToolDeny != nil && p.runtimeToolDeny(toolName) {
		return true, "WEB_SEARCH_DISABLED"
	}
	return false, ""
}

func recordViewFromPolicyArgs(args map[string]any) (string, bool) {
	if args == nil {
		return "", false
	}
	rawRecord, exists := args["record"]
	if !exists {
		return "", false
	}
	for key := range args {
		if key != "record" {
			return "", false
		}
	}
	var rec map[string]any
	switch rv := rawRecord.(type) {
	case map[string]any:
		rec = rv
	case interface{ RawJSONObject() (map[string]any, int) }:
		rec, _ = rv.RawJSONObject()
	default:
		return "", false
	}
	if rec == nil {
		return "", false
	}
	view, _ := rec["view"].(string)
	view = strings.TrimSpace(view)
	return view, view != ""
}

// EvaluateForList hides runtime-denied tools from the LLM schema; approval "ask"
// tools still appear when the profile allows them.
func (p *ProfilePolicyEngine) EvaluateForList(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	if denied, _ := p.runtimeDenied(eval.ToolName); denied {
		return &platform.PolicyDecision{Allowed: false}, nil
	}
	profileID := eval.ProfileID
	if profileID == "" {
		profileID = DefaultToolProfileID
	}
	if err := p.boundary.AssertToolAllowed(ctx, profileID, eval.ToolName, eval.ToolAccess); err != nil {
		return &platform.PolicyDecision{Allowed: false}, nil //nolint:nilerr // an authz denial is the decision, not a policy-evaluation failure
	}
	return &platform.PolicyDecision{
		Allowed:  true,
		Deferred: p.boundary.ToolDeferred(profileID, eval.ToolName, eval.ToolAccess),
	}, nil
}

// runtimeDenied reports a host-level exclusion and its reject code.
func (p *ProfilePolicyEngine) runtimeDenied(toolName string) (bool, string) {
	if p != nil && p.runtimeToolDeny != nil && p.runtimeToolDeny(toolName) {
		return true, "WEB_SEARCH_DISABLED"
	}
	return false, ""
}

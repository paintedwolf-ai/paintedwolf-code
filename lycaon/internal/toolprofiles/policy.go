package toolprofiles

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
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

// Evaluate checks whether a tool is allowed for the profile.
func (p *ProfilePolicyEngine) Evaluate(ctx context.Context, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	if denied, code := p.runtimeDenied(eval.ToolName); denied {
		return &platform.PolicyDecision{
			Blocked:     true,
			RejectCode:  code,
			RejectData:  map[string]any{"tool": eval.ToolName, "profile": eval.ProfileID},
			BlockReason: code.String(),
		}, nil
	}
	profileID := eval.ProfileID
	if profileID == "" {
		profileID = DefaultToolProfileID
	}
	if eval.NativeOperation != nil {
		return p.evaluateNativeOperation(ctx, profileID, eval)
	}
	if eval.Row != nil && p.grantsRow(ctx, profileID, eval) {
		return &platform.PolicyDecision{Allowed: true}, nil
	}
	if err := p.boundary.AssertToolAllowed(ctx, profileID, eval.ToolName, eval.ToolAccess); err != nil || eval.Row != nil {
		reject := policyBlockObservation(eval)
		return &platform.PolicyDecision{
			Blocked:     true,
			RejectCode:  reject.Code,
			RejectData:  reject.Data,
			BlockReason: reject.Code.String(),
		}, nil
	}
	return &platform.PolicyDecision{
		Allowed:  true,
		Deferred: p.boundary.ToolDeferred(profileID, eval.ToolName, eval.ToolAccess),
	}, nil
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
func (p *ProfilePolicyEngine) runtimeDenied(toolName string) (bool, policycode.Code) {
	if p != nil && p.runtimeToolDeny != nil && p.runtimeToolDeny(toolName) {
		return true, policycode.WebSearchDisabled
	}
	return false, policycode.Code{}
}

// grantsRow reports whether the profile grants the operation of a row. A denial
// of a released tool whose rules hold for the operation denies it too.
func (p *ProfilePolicyEngine) grantsRow(ctx context.Context, profile string, eval platform.PolicyContext) bool {
	for _, tool := range eval.Row.ReleasedTools {
		err := p.boundary.AssertToolAllowed(ctx, profile, tool, eval.ToolAccess)
		if err != nil && !errors.Is(err, sandbox.ErrToolNotAllowedByProfile) {
			return false
		}
	}
	reach, ok := p.ProfileRecordsReach(ctx, eval.SessionID, profile, recordrelations.Topology{})
	return ok && reach.WriteOperations[eval.ToolName] && slices.ContainsFunc(recordrelations.All(), func(relation recordrelations.Relation) bool {
		_, declared := relation.Write.OperationByID(eval.ToolName)
		return declared && reach.AllowedKind(relation.Kind)
	})
}

package toolprofiles

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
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

func (p *ProfilePolicyEngine) RecallRecordOnly(ctx context.Context, profileID string) bool {
	if p == nil {
		return false
	}
	if source, ok := p.boundary.(interface {
		RecallRecordOnly(context.Context, string) bool
	}); ok {
		return source.RecallRecordOnly(ctx, profileID)
	}
	return false
}

func (p *ProfilePolicyEngine) RecallViewPolicy(ctx context.Context, profileID string) (grants, denies map[string]bool, recordOnly, recallDenied bool) {
	if p == nil {
		return nil, nil, false, false
	}
	if source, ok := p.boundary.(interface {
		RecallViewPolicy(context.Context, string) (map[string]bool, map[string]bool, bool, bool)
	}); ok {
		grants, denies, recordOnly, recallDenied = source.RecallViewPolicy(ctx, profileID)
	}
	if denied, _ := p.runtimeDenied("recall"); denied {
		return nil, maps.Clone(denies), recordOnly, true
	}
	var clonedGrants, clonedDenies map[string]bool
	mutated := false
	for _, vc := range toolcontract.BuiltinRecallViewContracts() {
		if vc.Operation == "" {
			continue
		}
		if denied, _ := p.runtimeDenied(vc.Operation); denied {
			if !mutated {
				clonedGrants = maps.Clone(grants)
				clonedDenies = maps.Clone(denies)
				if clonedDenies == nil {
					clonedDenies = map[string]bool{}
				}
				mutated = true
			}
			delete(clonedGrants, vc.Name)
			clonedDenies[vc.Name] = true
		}
	}
	if mutated {
		grants, denies = clonedGrants, clonedDenies
	}
	if recordOnly && len(grants) == 0 {
		return nil, denies, true, true
	}
	return grants, denies, recordOnly, recallDenied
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

func (p *ProfilePolicyEngine) evaluateRecallInvocation(ctx context.Context, profileID string, eval platform.PolicyContext) (*platform.PolicyDecision, error) {
	grants, denies, recordOnly, recallDenied := p.RecallViewPolicy(ctx, profileID)
	recallAllowed := p.boundary.AssertToolAllowed(ctx, profileID, "recall", eval.ToolAccess) == nil
	if recallDenied {
		reject := policyBlockObservation(eval)
		return &platform.PolicyDecision{
			Blocked:     true,
			RejectCode:  reject.Code,
			RejectData:  reject.Data,
			BlockReason: reject.Code,
		}, nil
	}
	genericAllowed := recallAllowed && !recordOnly
	if !genericAllowed && len(grants) == 0 {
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
		if !ok || (view != "help" && (!grants[view] || denies[view])) {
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
			if view, ok := recordViewFromPolicyArgs(eval.ToolArgs); ok && view != "help" {
				if denies[view] {
					reject := policyBlockObservation(eval)
					return &platform.PolicyDecision{
						Blocked:     true,
						RejectCode:  reject.Code,
						RejectData:  reject.Data,
						BlockReason: reject.Code,
					}, nil
				}
				viewOps := sandbox.KnownRecallViewOperations()
				if op := viewOps[view]; op != "" {
					if _, retired := toolcontract.Retired(op); retired && !grants[view] {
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
		}
	}
	return &platform.PolicyDecision{
		Allowed:  true,
		Deferred: p.boundary.ToolDeferred(profileID, eval.ToolName, eval.ToolAccess),
	}, nil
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

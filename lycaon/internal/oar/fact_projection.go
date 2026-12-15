package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// activation publishes occurrence facts under their rule-visible names.
// occurrenceIdentityFacts are host facts the occurrence itself establishes —
// rejection identity, caller, role, profile, posture, anchor, and counters —
// which occurrence data never replaces.
var occurrenceIdentityFacts = map[string]bool{
	"paintedwolf.rejection_code": true, "paintedwolf.principal": true, "paintedwolf.principal_roles": true,
	"paintedwolf.session_role": true, "paintedwolf.tool_profile": true, "paintedwolf.session_posture": true,
	"paintedwolf.anchor": true, "paintedwolf.credential_decisions": true,
	"paintedwolf.active_worker_count": true, "paintedwolf.active_read_count": true, "paintedwolf.active_write_count": true,
	"paintedwolf.worker_spawn_blocked": true,
}

// ProjectActivation projects gc through the validated FactPublisher for its
// captured declaration and returns the flat activation map.
func ProjectActivation(gc *GuardContext) (map[string]any, error) {
	return activationWithDeclaration(gc, gc.effectiveDeclaration())
}

func activationWithDeclaration(gc *GuardContext, decl *EngineDeclaration) (map[string]any, error) {
	_, out, err := publishOccurrence(gc, decl)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func publishOccurrence(gc *GuardContext, decl *EngineDeclaration) (*FactPublisher, map[string]any, error) {
	if gc == nil {
		gc = NewGuardContext()
	}
	if decl == nil {
		decl = InstalledEngineDeclaration()
	}
	bindings, err := decl.HostBindingSet()
	if err != nil {
		return nil, nil, fmt.Errorf("oar activation: %w", err)
	}
	var pub *FactPublisher
	if strings.TrimSpace(gc.Anchor) != "" {
		pub, err = bindings.NewPublisher(EvaluationContext{
			Anchor:      gc.Anchor,
			SessionRole: gc.Session.Role,
			Guard:       gc,
		})
	} else {
		pub, err = bindings.NewContextFreePublisher(gc.Session.Role, gc)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("oar activation: %w", err)
	}
	reservedReview := reservedReviewFactNames(decl)
	// Publish diagnostic metadata first at AuthorityDiagnostic so authoritative
	// domains and engine identity/counters always supersede it.
	if err := publishDiagnosticMetadata(pub, gc, decl, reservedReview); err != nil {
		return nil, nil, err
	}
	if err := publishTypedDomainBindings(pub, gc, decl); err != nil {
		return nil, nil, err
	}
	if err := publishRecoveryToolDefaultsAndLazy(pub, gc, decl); err != nil {
		return nil, nil, err
	}
	if err := publishAuthoritativeDerivations(pub, gc, decl); err != nil {
		return nil, nil, err
	}
	if gc.FromScenario {
		if err := publishFixtureObservations(pub, gc, decl, reservedReview); err != nil {
			return nil, nil, err
		}
	}
	if err := publishTypedReviewFactsOnPublisher(gc, pub, reservedReview); err != nil {
		return nil, nil, err
	}
	if err := pub.ValidateRequired(); err != nil {
		return nil, nil, fmt.Errorf("oar activation: %w", err)
	}
	projected := pub.Project()
	return pub, projected, nil
}

func narrowCapabilityRecoveryByProjectedSchema(out map[string]any, reach toolreach.Request, tool string) {
	if !reach.Known() || tool == "" || reach.Status(tool) != toolreach.Callable {
		return
	}
	if _, hasSchema := reach.ToolSchema(tool); !hasSchema {
		return
	}
	if cur, ok := out["paintedwolf.capability_request_fields"].([]string); ok {
		admitted := make([]string, 0, len(cur))
		for _, field := range cur {
			if reach.AcceptsField(tool, "capability_request."+field) {
				admitted = append(admitted, field)
			}
		}
		out["paintedwolf.capability_request_fields"] = admitted
	}
	for _, field := range toolcontract.CapabilityRequestFields() {
		if !reach.AcceptsField(tool, "capability_request."+field) {
			out["paintedwolf.supports_"+field] = false
			out["paintedwolf.missing_capability_"+field] = false
		}
	}
}

// counterActivation projects the per-session counts the engine maintains.
func counterActivation(gc *GuardContext) map[string]any {
	return map[string]any{
		"fire_count":            gc.Counters.FireCount,
		"breaker_count":         gc.Counters.BreakerCount,
		"same_code_reject_run":  gc.Counters.SameCodeRejectRun,
		"same_call_run":         gc.Counters.SameCallRun,
		"credential_decisions":  gc.Counters.CredentialDecisions,
		"repeat_count":          gc.Counters.RepeatCount,
		"fruitless_search_run":  gc.Counters.FruitlessSearchRun,
		"code_reject_responses": gc.Counters.CodeRejectResponses,
		"deferred_unactivated":  gc.Counters.DeferredUnactivated,
	}
}

func mapOrEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func strList(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func mapList(v []any) []map[string]any {
	if len(v) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(v))
	for _, item := range v {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

package oar

import (
	"testing"

	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEvalSelectionUsesDeclaredPredicatesDespiteObservedRejection(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "load schema", err)
	rules := NewRuleSet([]*Rule{
		{ID: "APPROVAL_RULE_DENIED", Code: policycode.ApprovalRuleDenied, Kind: KindPolicy, Anchor: AnchorToolHandler, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: "policy_denied"},
		{ID: "WRITE_PATH_DENIED", Code: policycode.WritePathDenied, Kind: KindPolicy, Anchor: AnchorToolHandler, Effect: oarcore.EffectBlock, Enforcement: "enforce", When: "policy_denied"},
	})
	pipeline := NewGuardPipeline(rules, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolHandler)
	for _, mode := range []string{"anchor", "stage"} {
		for _, code := range []string{"WRITE_PATH_DENIED", "TOOL_ARGS_INVALID", ""} {
			t.Run(mode+"/"+code, func(t *testing.T) {
				gc := NewGuardContext()
				gc.Invocation.Tool = "future_tool"
				gc.Rejection.PolicyDenied = true
				gc.ObservedRejectCode, _ = policycode.Resolve(code)
				var result *PipelineResult
				var err error
				if mode == "anchor" {
					result, err = pipeline.EvaluateBlock(t.Context(), AnchorToolHandler, gc)
				} else {
					result, err = pipeline.Evaluate(t.Context(), StageFromAnchor(AnchorToolHandler), gc)
				}
				testutil.FailErr(t, "evaluate rejection", err)
				want := "APPROVAL_RULE_DENIED"
				if result.Decision == nil || result.Decision.Code.String() != want {
					t.Fatalf("decision = %+v, want %s", result.Decision, want)
				}
			})
		}
	}
}

func TestFact21RejectionMetadataCannotReplaceOccurrenceIdentity(t *testing.T) {
	gc := NewGuardContext()
	gc.ObserveToolCall("mcp_provider_action", nil)
	gc.Session.Principal = "person"
	gc.Session.PermissionProfile = "restricted"
	gc.ObservedRejectCode = policycode.WritePathDenied
	gc.PutRejectData(policycode.WritePathDenied.String(), map[string]any{
		"tool": "spoofed", "principal": "spoofed", "profile": "spoofed", "rejection_code": "spoofed",
	})
	facts := mustActivation(t, gc)
	for name, want := range map[string]string{
		"tool": "mcp_provider_action", "paintedwolf.principal": "person", "paintedwolf.tool_profile": "restricted", "paintedwolf.rejection_code": "WRITE_PATH_DENIED",
	} {
		if facts[name] != want {
			t.Errorf("[OAR-PROF-2] metadata replaced %s: got %v, want %s", name, facts[name], want)
		}
	}
}

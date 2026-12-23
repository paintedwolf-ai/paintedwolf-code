package policyfacts

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestAllSourceNavDisabledHonorsSessionEffectiveRules(t *testing.T) {
	t.Parallel()

	enabledSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyReadContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
		{ID: sourcenav.PolicyAreaContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
	})
	disabledSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyReadContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: true},
		{ID: sourcenav.PolicyAreaContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: true},
	})
	missingEmitSet := oar.NewRuleSet([]*oar.Rule{
		{ID: "OTHER_RULE", Emit: "warn_advisory", Disabled: false},
	})
	partialSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyAreaContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
	})

	pipeline := oar.NewGuardPipeline(enabledSet, nil, nil)
	pipeline.SetRuleSetFor(func(_ context.Context, sessionID string) *oar.RuleSet {
		switch sessionID {
		case "sess-disabled":
			return disabledSet
		case "sess-missing":
			return missingEmitSet
		case "sess-partial":
			return partialSet
		case "sess-nil":
			return nil
		default:
			return enabledSet
		}
	})

	svc := &Service{Pipeline: pipeline}
	if svc.AllSourceNavDisabled(t.Context(), "sess-enabled") {
		t.Fatalf("expected sess-enabled to have source nav enabled")
	}
	if !svc.AllSourceNavDisabled(t.Context(), "sess-disabled") {
		t.Fatalf("expected sess-disabled to have all source nav policies disabled")
	}
	if !svc.AllSourceNavDisabled(t.Context(), "sess-missing") {
		t.Fatalf("expected sess-missing (no SourceNavigationNoteEmit rules) to fail closed")
	}
	nilSvc := &Service{Pipeline: oar.NewGuardPipeline(nil, nil, nil)}
	if !nilSvc.AllSourceNavDisabled(t.Context(), "sess-nil") {
		t.Fatalf("expected nil effective RuleSet to fail closed")
	}
	if svc.AllSourceNavDisabled(t.Context(), "sess-partial") {
		t.Fatalf("expected sess-partial with one enabled rule to stay enabled")
	}
	partialEnabled := svc.effectiveSourceNavPolicies(t.Context(), "sess-partial")
	if !partialEnabled[sourcenav.PolicyAreaContext] || partialEnabled[sourcenav.PolicyReadContext] {
		t.Fatalf("effectiveSourceNavPolicies(sess-partial) = %v, want only %s", partialEnabled, sourcenav.PolicyAreaContext)
	}
}

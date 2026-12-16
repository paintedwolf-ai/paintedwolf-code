package policyfacts

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestAllSourceNavDisabledHonorsSessionEffectiveRules(t *testing.T) {
	t.Parallel()

	enabledSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyReadContext, Disabled: false},
		{ID: sourcenav.PolicyWriteCalls, Disabled: false},
		{ID: sourcenav.PolicyAreaContext, Disabled: false},
	})
	disabledSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyReadContext, Disabled: true},
		{ID: sourcenav.PolicyWriteCalls, Disabled: true},
		{ID: sourcenav.PolicyAreaContext, Disabled: true},
	})

	pipeline := oar.NewGuardPipeline(enabledSet, nil, nil)
	pipeline.SetRuleSetFor(func(_ context.Context, sessionID string) *oar.RuleSet {
		if sessionID == "sess-disabled" {
			return disabledSet
		}
		return enabledSet
	})

	svc := &Service{Pipeline: pipeline}
	if svc.AllSourceNavDisabled(t.Context(), "sess-enabled") {
		t.Fatalf("expected sess-enabled to have source nav enabled")
	}
	if !svc.AllSourceNavDisabled(t.Context(), "sess-disabled") {
		t.Fatalf("expected sess-disabled to have all source nav policies disabled")
	}
}

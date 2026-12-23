package policyfacts

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestAllSourceNavDisabledHonorsSessionEffectiveRules(t *testing.T) {
	t.Parallel()

	enabledSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyReadContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
		{ID: sourcenav.PolicyWriteCalls, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
		{ID: sourcenav.PolicyAreaContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
	})
	disabledSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyReadContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: true},
		{ID: sourcenav.PolicyWriteCalls, Emit: guidance.SourceNavigationNoteEmit, Disabled: true},
		{ID: sourcenav.PolicyAreaContext, Emit: guidance.SourceNavigationNoteEmit, Disabled: true},
	})
	missingEmitSet := oar.NewRuleSet([]*oar.Rule{
		{ID: "OTHER_RULE", Emit: "warn_advisory", Disabled: false},
	})
	partialSet := oar.NewRuleSet([]*oar.Rule{
		{ID: sourcenav.PolicyWriteCalls, Emit: guidance.SourceNavigationNoteEmit, Disabled: false},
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
	if !partialEnabled[sourcenav.PolicyWriteCalls] || partialEnabled[sourcenav.PolicyReadContext] || partialEnabled[sourcenav.PolicyAreaContext] {
		t.Fatalf("effectiveSourceNavPolicies(sess-partial) = %v, want only %s", partialEnabled, sourcenav.PolicyWriteCalls)
	}
}

func TestSettleSourceNavigationChecksEmittedNoteNotSurroundingOutput(t *testing.T) {
	t.Parallel()

	pointer := "/session/outputs/nav-detail-42.txt"
	// Even when the command output itself contains the exact pointer spelling,
	// a clipped or suppressed advisory note must NOT settle as delivered.
	outputWithPointer := "command echoed " + pointer + "\n"
	clippedNote := "Note: callers available (link clipped)"
	deliveredClipped := outputWithPointer + "\n" + clippedNote
	deliveredWithPointer := outputWithPointer + "\nNote: callers; see " + pointer

	factsRendered := guidance.ToolResultFacts{}.
		WithFeedback(policycode.SourceWriteCalls, nil, nil).
		WithRendered(policycode.SourceWriteCalls)

	svc := &Service{}

	// Verify emittedNote extraction: pointer only in output must NOT match emittedNote.
	emittedClipped := ""
	if len(deliveredClipped) >= len(outputWithPointer) && deliveredClipped[:len(outputWithPointer)] == outputWithPointer {
		emittedClipped = deliveredClipped[len(outputWithPointer):]
	}
	if emittedClipped != "\n"+clippedNote {
		t.Fatalf("emittedClipped = %q, want %q", emittedClipped, "\n"+clippedNote)
	}

	// Exercise settleSourceNavigation with both clipped and delivered notes via a real PendingNote.
	pending := sourcenav.PendingNote{
		Note: sourcenav.Note{
			Policy:  sourcenav.PolicyWriteCalls,
			Summary: "callers",
			Pointer: pointer,
		},
	}
	if svc.noteLinkDelivered(pending, factsRendered, outputWithPointer, deliveredClipped) {
		t.Fatalf("clipped note whose pointer appeared only in surrounding output must NOT settle as delivered")
	}
	if svc.noteLinkDelivered(pending, factsRendered, outputWithPointer, outputWithPointer) {
		t.Fatalf("suppressed note whose pointer appeared only in surrounding output must NOT settle as delivered")
	}
	if !svc.noteLinkDelivered(pending, factsRendered, outputWithPointer, deliveredWithPointer) {
		t.Fatalf("note that actually emitted pointer must settle as delivered")
	}
}

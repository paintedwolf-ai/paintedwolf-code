package oar

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/oarcore"
)

// AdvisorySink delivers frozen policy results without reevaluation.
type AdvisorySink func(context.Context, string, string, *Decision) error

func (p *GuardPipeline) SetAdvisorySink(sink AdvisorySink) { p.advisorySink = sink }

func (p *GuardPipeline) deliverAdvisories(ctx context.Context, anchor string, gc *GuardContext, result *PipelineResult) error {
	if result.Decision == nil || (result.Decision.Effect != oarcore.EffectWarn && result.Decision.Effect != oarcore.EffectNudge) {
		return nil
	}
	if p.advisorySink == nil {
		return nil // Standalone evaluators return the decision to their caller.
	}
	if err := p.advisorySink(ctx, gc.Session.SessionID, anchor, result.Decision); err != nil {
		return fmt.Errorf("deliver policy advisories at %s: %w", anchor, err)
	}
	return nil
}

// InlineAdvisory selects result warnings and parent-directed worker feedback.
func InlineAdvisory(anchor string, effect oarcore.Effect) bool {
	if anchor == AnchorWorkerFinalize {
		return true
	}
	return effect == oarcore.EffectWarn && (anchor == AnchorToolPost || anchor == AnchorCredentialAssignment || anchor == AnchorReferencePublication)
}

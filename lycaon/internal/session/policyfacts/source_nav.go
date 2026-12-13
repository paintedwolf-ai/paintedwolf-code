package policyfacts

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetSourceNav binds the CT04 source navigation evaluator for post-invoke notes.
func (m *Service) SetSourceNav(svc *sourcenav.Service) {
	if m != nil {
		m.sourceNav = svc
	}
}

func (m *Service) observeSourceNavigation(
	ctx context.Context,
	gc *oar.GuardContext,
	sess *api.Session,
	tool string,
	raised guidance.ToolResultFacts,
) {
	if m == nil || gc == nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	if !raised.Succeeded() || raised.SourceNav.Empty() {
		return
	}
	if tool != "command" && tool != "python" {
		return
	}
	svc := m.sourceNav
	if svc == nil {
		return
	}
	note, ok := svc.Evaluate(ctx, sourcenav.EvaluateInput{
		SessionID:   sess.ID,
		TurnID:      raised.SourceNav.InvocationID,
		CallerID:    sess.ID,
		Observation: raised.SourceNav,
	})
	if !ok {
		return
	}
	gc.Source.SourceNavPolicy = note.Policy
	gc.Source.SourceNavVariant = note.Variant
	gc.Source.SourceNavSummary = note.Summary
	gc.Source.SourceNavPath = note.Path
	gc.Source.SourceNavPointer = note.Pointer
}

package policyfacts

import (
	"context"
	"strings"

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
) (sourcenav.PendingNote, bool) {
	if m == nil || gc == nil || sess == nil || sess.IsWorkerChild() {
		return sourcenav.PendingNote{}, false
	}
	if !raised.Succeeded() || raised.SourceNav.Empty() {
		return sourcenav.PendingNote{}, false
	}
	if tool != "command" && tool != "python" {
		return sourcenav.PendingNote{}, false
	}
	svc := m.sourceNav
	if svc == nil {
		return sourcenav.PendingNote{}, false
	}
	disabled := m.disabledSourceNavPolicies()
	if disabled[sourcenav.PolicyReadContext] &&
		disabled[sourcenav.PolicyWriteCalls] &&
		disabled[sourcenav.PolicyAreaContext] {
		return sourcenav.PendingNote{}, false
	}
	meta := guidance.AdvisoryDeliveryMetaFromContext(ctx)
	turnID := firstNonEmptyTrimmed(meta.TurnID, guidance.TurnIDFromContext(ctx), raised.SourceNav.TurnID)
	if turnID == "" {
		// Suppress optional navigation notes when no genuine turn identity is present.
		return sourcenav.PendingNote{}, false
	}
	callerID := firstNonEmptyTrimmed(meta.CallerID, raised.SourceNav.CallerID, sess.ID)
	projectID := firstNonEmptyTrimmed(meta.ProjectID, sess.ProjectID)
	obs := raised.SourceNav
	if strings.TrimSpace(obs.InvocationID) == "" {
		obs.InvocationID = firstNonEmptyTrimmed(meta.OccurrenceKey, meta.ToolCallID)
	}
	pending, ok := svc.Prepare(ctx, sourcenav.EvaluateInput{
		SessionID:        sess.ID,
		ProjectID:        projectID,
		SessionOutputDir: strings.TrimSpace(meta.SessionOutputDir),
		TurnID:           turnID,
		CallerID:         callerID,
		Observation:      obs,
		DisabledPolicies: disabled,
	})
	if !ok {
		return sourcenav.PendingNote{}, false
	}
	if pending.HasNote() {
		gc.Source.SourceNavPolicy = pending.Note.Policy
		gc.Source.SourceNavVariant = pending.Note.Variant
		gc.Source.SourceNavSummary = pending.Note.Summary
		gc.Source.SourceNavPath = pending.Note.Path
		gc.Source.SourceNavPointer = pending.Note.Pointer
	}
	return pending, true
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (m *Service) settleSourceNavigation(pending sourcenav.PendingNote, deliveredFacts guidance.ToolResultFacts) {
	if m == nil || m.sourceNav == nil {
		return
	}
	linesDelivered := !deliveredFacts.ContentReplaced && deliveredFacts.Succeeded()
	noteDelivered := linesDelivered && pending.HasNote() &&
		deliveredFacts.HasCode(pending.Note.Policy) &&
		deliveredFacts.RenderedCode(pending.Note.Policy)
	m.sourceNav.Settle(pending, linesDelivered, noteDelivered)
}

func (m *Service) disabledSourceNavPolicies() map[string]bool {
	out := map[string]bool{
		sourcenav.PolicyReadContext: true,
		sourcenav.PolicyWriteCalls:  true,
		sourcenav.PolicyAreaContext: true,
	}
	if m == nil || m.Pipeline == nil || m.Pipeline.Rules() == nil {
		return out
	}
	for _, rule := range m.Pipeline.Rules().All() {
		if _, tracked := out[rule.ID]; tracked && !rule.Disabled {
			out[rule.ID] = false
		}
	}
	return out
}

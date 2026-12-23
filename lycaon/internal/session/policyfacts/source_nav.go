package policyfacts

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetSourceNav binds the CT04 source navigation evaluator for post-invoke notes.
func (m *Service) SetSourceNav(svc *sourcenav.Service) {
	if m != nil {
		m.sourceNav = svc
	}
}

// BeginSourceNavTurn establishes authoritative turn ownership for sessionID.
func (m *Service) BeginSourceNavTurn(sessionID, turnID string) {
	if m != nil && m.sourceNav != nil {
		m.sourceNav.BeginTurn(sessionID, turnID)
	}
}

// EndSourceNavTurn releases authoritative turn ownership when turnID is still active.
func (m *Service) EndSourceNavTurn(sessionID, turnID string) {
	if m != nil && m.sourceNav != nil {
		m.sourceNav.EndTurn(sessionID, turnID)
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
	enabled := m.effectiveSourceNavPolicies(ctx, sess.ID)
	if len(enabled) == 0 {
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
		EnabledPolicies:  enabled,
	})
	if !ok {
		return sourcenav.PendingNote{}, false
	}
	if pending.HasNote() {
		gc.Source.SourceNavPolicy = strings.TrimSpace(pending.Note.Policy)
		gc.Source.SourceNavSummary = strings.TrimSpace(pending.Note.Summary)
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

func (m *Service) settleSourceNavigation(pending sourcenav.PendingNote, deliveredFacts guidance.ToolResultFacts, output, delivered string) {
	if m == nil || m.sourceNav == nil {
		return
	}
	linesDelivered := !deliveredFacts.ContentReplaced && deliveredFacts.Succeeded()
	noteDelivered := linesDelivered && m.noteLinkDelivered(pending, deliveredFacts, output, delivered)
	m.sourceNav.Settle(pending, linesDelivered, noteDelivered)
}

func (m *Service) noteLinkDelivered(pending sourcenav.PendingNote, deliveredFacts guidance.ToolResultFacts, output, delivered string) bool {
	policyCode, ok := policycode.Resolve(pending.Note.Policy)
	if !pending.HasNote() || !ok || !deliveredFacts.HasCode(policyCode) || !deliveredFacts.RenderedCode(policyCode) {
		return false
	}
	if !strings.HasPrefix(delivered, output) {
		return false
	}
	emittedNote := delivered[len(output):]
	if output != "" && !strings.HasPrefix(emittedNote, "\n") {
		return false
	}
	if !strings.Contains(emittedNote, pending.Note.Summary) {
		return false
	}
	if pending.Note.Pointer != "" && !strings.Contains(emittedNote, pending.Note.Pointer) {
		return false
	}
	return true
}

// AllSourceNavDisabled reports whether every optional source-navigation policy
// is absent or disabled for the session's effective rule set.
func (m *Service) AllSourceNavDisabled(ctx context.Context, sessionID string) bool {
	return len(m.effectiveSourceNavPolicies(ctx, sessionID)) == 0
}

// effectiveSourceNavPolicies returns the enabled policy IDs whose effective OAR
// rule declares guidance.SourceNavigationNoteEmit. Missing or disabled rules
// are omitted so evaluation fails closed.
func (m *Service) effectiveSourceNavPolicies(ctx context.Context, sessionID string) map[string]bool {
	if m == nil || m.Pipeline == nil {
		return nil
	}
	rules := m.Pipeline.EffectiveRules(ctx, sessionID)
	if rules == nil {
		return nil
	}
	var out map[string]bool
	for _, rule := range rules.All() {
		if strings.TrimSpace(rule.Emit) != guidance.SourceNavigationNoteEmit || rule.Disabled {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[rule.ID] = true
	}
	return out
}

package toolhost

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// GuidanceNudger queues structured coordinator guidance after non-blocking grounding warnings.
type GuidanceNudger interface {
	QueueNudge(ctx context.Context, sessionID, code string, data map[string]any)
}

// GroundingService audits record_finding findings against the evidence ledger.
type GroundingService struct {
	Config    grounding.GroundingConfig
	State     *grounding.StateStore
	Ledger    guidance.EvidenceLedgerReader
	RejectFmt *guidance.StaticRejectFormatter
	Nudger    GuidanceNudger
}

// AuditFinding grounds a record_finding finding (summary + optional ref) against the
// evidence ledger before it lands in the findings store. Returns a structured reject
// in block mode / on escalation; in warn mode it queues a guidance nudge and allows
// the finding.
func (s *GroundingService) AuditFinding(ctx context.Context, summary, ref string, tctx tools.ToolContext) error {
	if s == nil {
		return nil
	}
	mode := s.Config.WriteGroundingMode()
	if mode == grounding.ModeOff {
		return nil
	}
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	if sessionID == "" {
		return nil
	}
	if s.State != nil && s.State.IsEscalated(sessionID) && s.Config.CircuitBreaker.Blocks() {
		return findingReject(policycode.FindingUngrounded, true, map[string]any{"reason": "grounding_escalated"})
	}
	if s.Ledger == nil {
		return nil
	}
	ev, err := s.Ledger.LoadLedger(ctx, sessionID)
	if err != nil {
		return err
	}
	eval := guidance.EvaluateFindingSummary(tctx.ActiveRootPath(), summary, ref, ev)
	if eval.Grounded {
		if s.State != nil {
			state := s.State.Get(sessionID)
			grounding.ResetUngroundedStreak(&state)
			s.State.Set(sessionID, state)
		}
		return nil
	}
	if s.State != nil {
		state := s.State.Get(sessionID)
		grounding.ApplyUngroundedWarning(
			&state,
			s.Config.CircuitBreaker.MaxUngroundedWarnings,
			s.Config.CircuitBreaker.MaxConsecutiveUngrounded,
			s.Config.CircuitBreaker.Blocks(),
		)
		s.State.Set(sessionID, state)
		blocked := state.Escalated && s.Config.CircuitBreaker.Blocks()
		if blocked || mode == grounding.ModeBlock {
			return findingReject(eval.Code, blocked, guidance.GroundingHintData(eval.Offenders, ev))
		}
	} else if mode == grounding.ModeBlock {
		return findingReject(eval.Code, false, guidance.GroundingHintData(eval.Offenders, ev))
	}
	if s.Nudger != nil {
		s.Nudger.QueueNudge(ctx, sessionID, eval.Code.String(), guidance.OffenderHintData(eval.Offenders))
	}
	return nil
}

// AuditFindingRow grounds a finding written as a row. Its reference must be one
// the author has observed in every grounding mode, and AuditFinding applies to it
// as to the tool's.
func (s *GroundingService) AuditFindingRow(ctx context.Context, summary, ref string, tctx tools.ToolContext) error {
	if s == nil || s.Ledger == nil {
		return errors.New("the evidence of this session is not available")
	}
	ev, err := s.Ledger.LoadLedger(ctx, strings.TrimSpace(tctx.Identity.SessionID))
	if err != nil {
		return err
	}
	if !guidance.EvaluateFindingSummary(tctx.ActiveRootPath(), summary, ref, ev).Grounded {
		return findingReject(policycode.FindingUngrounded, false, map[string]any{"reason": "reference_unobserved", "ref": ref})
	}
	return s.AuditFinding(ctx, summary, ref, tctx)
}

func findingReject(code policycode.Code, blocked bool, data map[string]any) error {
	return &toolrejection.ToolReject{Code: code, Data: data, FindingBreakerBlocked: blocked}
}

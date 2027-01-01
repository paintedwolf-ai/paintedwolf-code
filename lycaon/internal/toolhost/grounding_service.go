package toolhost

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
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
	if s == nil || s.Config.WriteGroundingMode() == grounding.ModeOff {
		return nil
	}
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	if sessionID == "" {
		return nil
	}
	if s.escalated(sessionID) {
		return escalatedReject()
	}
	if s.Ledger == nil {
		return nil
	}
	eval, ev, err := s.evaluateFinding(ctx, sessionID, summary, ref, tctx)
	if err != nil {
		return err
	}
	blocked := s.countFinding(sessionID, eval.Grounded)
	if eval.Grounded {
		return nil
	}
	if blocked || s.Config.WriteGroundingMode() == grounding.ModeBlock {
		return findingReject(eval.Code, blocked, guidance.GroundingHintData(eval.Offenders, ev))
	}
	if s.Nudger != nil {
		s.Nudger.QueueNudge(ctx, sessionID, eval.Code.String(), guidance.OffenderHintData(eval.Offenders))
	}
	return nil
}

// AuditFindingRow grounds a finding written as a row. Its reference must be one
// the author has observed in every grounding mode. Outside mode off it counts
// toward the breaker as the tool's findings do, refused or not, but once: not
// again when the same row is judged after a wait.
func (s *GroundingService) AuditFindingRow(ctx context.Context, summary, ref string, again bool, tctx tools.ToolContext) error {
	if s == nil || s.Ledger == nil {
		return errors.New("the evidence of this session is not available")
	}
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	counted := s.Config.WriteGroundingMode() != grounding.ModeOff
	if counted && s.escalated(sessionID) {
		return escalatedReject()
	}
	eval, _, err := s.evaluateFinding(ctx, sessionID, summary, ref, tctx)
	if err != nil {
		return err
	}
	blocked := counted && !again && s.countFinding(sessionID, eval.Grounded)
	if eval.Grounded {
		return nil
	}
	return findingReject(eval.Code, blocked, map[string]any{"reason": "reference_unobserved", "ref": ref})
}

func (s *GroundingService) evaluateFinding(ctx context.Context, sessionID, summary, ref string, tctx tools.ToolContext) (guidance.FindingGroundingEval, evidence.Ledger, error) {
	ev, err := s.Ledger.LoadLedger(ctx, sessionID)
	if err != nil {
		return guidance.FindingGroundingEval{}, ev, err
	}
	roots := evidence.CitationRoots{ProjectDir: tctx.ActiveRootPath(), Roots: tctx.Source.Roots, ActiveRootID: tctx.Source.ActiveRootID}
	return guidance.EvaluateFindingSummary(roots, summary, ref, ev), ev, nil
}

func (s *GroundingService) escalated(sessionID string) bool {
	return s.State != nil && s.State.IsEscalated(sessionID) && s.Config.CircuitBreaker.Blocks()
}

// countFinding records one finding with the breaker and reports whether the
// breaker blocks it.
func (s *GroundingService) countFinding(sessionID string, grounded bool) bool {
	if s.State == nil {
		return false
	}
	state := s.State.Get(sessionID)
	if grounded {
		grounding.ResetUngroundedStreak(&state)
	} else {
		grounding.ApplyUngroundedWarning(
			&state,
			s.Config.CircuitBreaker.MaxUngroundedWarnings,
			s.Config.CircuitBreaker.MaxConsecutiveUngrounded,
			s.Config.CircuitBreaker.Blocks(),
		)
	}
	s.State.Set(sessionID, state)
	return !grounded && state.Escalated && s.Config.CircuitBreaker.Blocks()
}

func escalatedReject() error {
	return findingReject(policycode.FindingUngrounded, true, map[string]any{"reason": "grounding_escalated"})
}

func findingReject(code policycode.Code, blocked bool, data map[string]any) error {
	return &toolrejection.ToolReject{Code: code, Data: data, FindingBreakerBlocked: blocked}
}

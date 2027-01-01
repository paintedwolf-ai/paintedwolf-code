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

// GroundingService audits shared findings against the evidence ledger.
type GroundingService struct {
	Config    grounding.GroundingConfig
	State     *grounding.StateStore
	Ledger    guidance.EvidenceLedgerReader
	RejectFmt *guidance.StaticRejectFormatter
}

// AuditFinding grounds a shared finding. Its reference must be one the author
// has observed, in every grounding mode. Outside mode off it counts toward the
// breaker, refused or not, but once: not again when the same row is judged
// after a wait.
func (s *GroundingService) AuditFinding(ctx context.Context, summary, ref string, again bool, tctx tools.ToolContext) error {
	if s == nil || s.Ledger == nil {
		return errors.New("the evidence of this session is not available")
	}
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	counted := s.Config.WriteGroundingMode() != grounding.ModeOff
	if counted && s.escalated(sessionID) {
		return escalatedReject()
	}
	eval, ev, err := s.evaluateFinding(ctx, sessionID, summary, ref, tctx)
	if err != nil {
		return err
	}
	blocked := counted && !again && s.countFinding(sessionID, eval.Grounded)
	if eval.Grounded {
		return nil
	}
	data := guidance.GroundingHintData(eval.Offenders, ev)
	data["reason"] = "reference_unobserved"
	if eval.UnreadFile != "" {
		data["citation_file"] = eval.UnreadFile
	}
	return findingReject(eval.Code, blocked, data)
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

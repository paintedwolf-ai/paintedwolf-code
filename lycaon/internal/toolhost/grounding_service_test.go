package toolhost

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type stubEvidenceLedgerReader struct {
	ledger evidence.Ledger
	calls  int
}

func (r *stubEvidenceLedgerReader) LoadLedger(_ context.Context, _ string) (evidence.Ledger, error) {
	r.calls++
	return r.ledger, nil
}

type recordingGuidanceNudger struct {
	codes []string
}

func (n *recordingGuidanceNudger) QueueNudge(_ context.Context, _ string, code string, _ map[string]any) {
	n.codes = append(n.codes, code)
}

func TestGroundingServiceAuditFindingModesAndCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session-grounding"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: t.TempDir()}}},
	}
	const ungroundedSummary = "Checked src/unobserved.go and confirmed the handler returns 200."
	const ungroundedRef = "src/unobserved.go"

	t.Run("off_mode_allows_ungrounded", func(t *testing.T) {
		ledger := &stubEvidenceLedgerReader{}
		nudger := &recordingGuidanceNudger{}
		svc := &GroundingService{
			Config: grounding.GroundingConfig{
				Write: grounding.GroundingModeConfig{Mode: grounding.ModeOff},
			},
			Ledger: ledger,
			Nudger: nudger,
		}
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, tctx); err != nil {
			t.Fatalf("AuditFinding(off) = %v, want nil", err)
		}
		if ledger.calls != 0 || len(nudger.codes) != 0 {
			t.Fatalf("off mode touched ledger=%d nudger=%v, want none", ledger.calls, nudger.codes)
		}
	})

	t.Run("block_mode_without_state_rejects", func(t *testing.T) {
		ledger := &stubEvidenceLedgerReader{}
		svc := &GroundingService{
			Config: grounding.GroundingConfig{
				Write: grounding.GroundingModeConfig{Mode: grounding.ModeBlock},
			},
			Ledger: ledger,
		}
		err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, tctx)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.FindingUngrounded {
			t.Fatalf("AuditFinding(block, nil state) = %v, want ToolReject %s", err, policycode.FindingUngrounded)
		}
	})

	t.Run("warn_mode_escalates_and_blocks_subsequent_findings", func(t *testing.T) {
		ledger := &stubEvidenceLedgerReader{}
		nudger := &recordingGuidanceNudger{}
		store := grounding.NewStateStore()
		svc := &GroundingService{
			Config: grounding.GroundingConfig{
				Write: grounding.GroundingModeConfig{Mode: grounding.ModeWarn},
				CircuitBreaker: grounding.CircuitBreakerConfig{
					MaxUngroundedWarnings:    1,
					MaxConsecutiveUngrounded: 1,
					EscalateMode:             grounding.EscalateBlock,
				},
			},
			State:  store,
			Ledger: ledger,
			Nudger: nudger,
		}
		err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, tctx)
		reject := toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.FindingUngrounded {
			t.Fatalf("first AuditFinding(escalating) = %v, want ToolReject %s", err, policycode.FindingUngrounded)
		}
		if !store.IsEscalated(tctx.Identity.SessionID) {
			t.Fatal("expected session state to be escalated after hitting breaker threshold")
		}
		// Subsequent call short-circuits on escalated blocking state before loading the ledger again.
		callsBefore := ledger.calls
		err = svc.AuditFinding(ctx, "any summary", "", tctx)
		reject = toolrejection.AsToolReject(err)
		if reject == nil || reject.Code != policycode.FindingUngrounded || reject.Data["reason"] != "grounding_escalated" {
			t.Fatalf("escalated AuditFinding = %v, want grounding_escalated reject", err)
		}
		if ledger.calls != callsBefore {
			t.Fatalf("escalated check loaded ledger again: %d -> %d", callsBefore, ledger.calls)
		}
	})

	t.Run("warn_mode_non_blocking_queues_nudge", func(t *testing.T) {
		ledger := &stubEvidenceLedgerReader{}
		nudger := &recordingGuidanceNudger{}
		svc := &GroundingService{
			Config: grounding.GroundingConfig{
				Write: grounding.GroundingModeConfig{Mode: grounding.ModeWarn},
				CircuitBreaker: grounding.CircuitBreakerConfig{
					MaxUngroundedWarnings:    3,
					MaxConsecutiveUngrounded: 3,
					EscalateMode:             grounding.EscalateFlag,
				},
			},
			State:  grounding.NewStateStore(),
			Ledger: ledger,
			Nudger: nudger,
		}
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, tctx); err != nil {
			t.Fatalf("AuditFinding(warn) = %v, want nil", err)
		}
		if len(nudger.codes) != 1 || nudger.codes[0] != policycode.FindingUngrounded.String() {
			t.Fatalf("nudger codes = %v, want [%s]", nudger.codes, policycode.FindingUngrounded.String())
		}
	})
}

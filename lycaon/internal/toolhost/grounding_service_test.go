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

	t.Run("grounded_finding_resets_only_own_session_consecutive_streak", func(t *testing.T) {
		rootDir := t.TempDir()
		ledger := &stubEvidenceLedgerReader{
			ledger: evidence.Ledger{
				Handles: map[string]evidence.Record{
					"read#1": {Handle: "read#1", Kind: "read", Path: "src/observed.go"},
				},
			},
		}
		nudger := &recordingGuidanceNudger{}
		store := grounding.NewStateStore()
		svc := &GroundingService{
			Config: grounding.GroundingConfig{
				Write: grounding.GroundingModeConfig{Mode: grounding.ModeWarn},
				CircuitBreaker: grounding.CircuitBreakerConfig{
					MaxUngroundedWarnings:    4,
					MaxConsecutiveUngrounded: 2,
					EscalateMode:             grounding.EscalateBlock,
				},
			},
			State:  store,
			Ledger: ledger,
			Nudger: nudger,
		}
		sessA := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-a"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: rootDir}}},
		}
		sessB := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-b"},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: rootDir}}},
		}
		// Both sessions record one ungrounded miss (streak=1, total=1).
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, sessA); err != nil {
			t.Fatalf("sessA first miss = %v, want warn nil", err)
		}
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, sessB); err != nil {
			t.Fatalf("sessB first miss = %v, want warn nil", err)
		}
		// Grounded finding in sessA resets sessA's consecutive streak only.
		if err := svc.AuditFinding(ctx, "Observed handler [read#1]", "read#1", sessA); err != nil {
			t.Fatalf("sessA grounded finding = %v, want nil", err)
		}
		// sessA can warn once more (streak=1, total=2) without escalating, then next miss hits streak=2 and blocks.
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, sessA); err != nil {
			t.Fatalf("sessA post-reset miss = %v, want warn nil", err)
		}
		if store.IsEscalated("sess-a") {
			t.Fatal("sessA escalated too early after grounded reset")
		}
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, sessA); toolrejection.AsToolReject(err) == nil {
			t.Fatalf("sessA second consecutive miss = %v, want escalation block", err)
		}
		// sessB's streak was NOT reset by sessA's grounded finding, so its next miss immediately escalates.
		if err := svc.AuditFinding(ctx, ungroundedSummary, ungroundedRef, sessB); toolrejection.AsToolReject(err) == nil {
			t.Fatalf("sessB second consecutive miss = %v, want immediate escalation block", err)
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

// The setting that lets the tool only warn about an unseen reference does not
// apply to a finding written as a row.
func TestAFindingRowNeedsAnObservedReferenceInEveryMode(t *testing.T) {
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session-grounding"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: t.TempDir()}}},
	}
	seen := evidence.Ledger{
		Handles: map[string]evidence.Record{"read#1": {
			Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "src/handler.go",
			Body: []string{"10\tfunc handle() {}"}, LineRanges: []evidence.LineRange{{Start: 10, End: 10}},
		}},
		ByPath: map[string][]string{"src/handler.go": {"read#1"}},
	}
	for _, mode := range []grounding.Mode{grounding.ModeOff, grounding.ModeWarn, grounding.ModeBlock} {
		svc := &GroundingService{
			Config: grounding.GroundingConfig{Write: grounding.GroundingModeConfig{Mode: mode}},
			Ledger: &stubEvidenceLedgerReader{ledger: seen},
		}
		if err := svc.AuditFindingRow(t.Context(), "The handler returns 404.", "src/handler.go:10", false, tctx); err != nil {
			t.Errorf("%s: an observed reference is refused: %v", mode, err)
		}
		err := svc.AuditFindingRow(t.Context(), "The handler returns 404.", "src/unseen.go:10", false, tctx)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FindingUngrounded {
			t.Errorf("%s: an unseen reference: %v", mode, err)
		}
	}
}

// A finding counts toward the breaker once, by row as by the tool and whether it
// is refused or not. Mode off counts nothing.
func TestAFindingRowCountsTowardTheBreakerAsTheToolsDo(t *testing.T) {
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session-grounding"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: t.TempDir()}}},
	}
	seen := evidence.Ledger{
		Handles: map[string]evidence.Record{"read#1": {
			Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "src/handler.go",
			Body: []string{"10\tfunc handle() {}"}, LineRanges: []evidence.LineRange{{Start: 10, End: 10}},
		}},
		ByPath: map[string][]string{"src/handler.go": {"read#1"}},
	}
	refs := []string{"src/unseen.go:10", "src/handler.go:10", "src/unseen.go:10", "src/unseen.go:11", "src/handler.go:10"}
	for _, mode := range []grounding.Mode{grounding.ModeOff, grounding.ModeWarn, grounding.ModeBlock} {
		for _, escalate := range []grounding.EscalateMode{grounding.EscalateFlag, grounding.EscalateBlock} {
			service := func() *GroundingService {
				return &GroundingService{
					Config: grounding.GroundingConfig{
						Write:          grounding.GroundingModeConfig{Mode: mode},
						CircuitBreaker: grounding.CircuitBreakerConfig{MaxUngroundedWarnings: 9, MaxConsecutiveUngrounded: 2, EscalateMode: escalate},
					},
					State: grounding.NewStateStore(), Ledger: &stubEvidenceLedgerReader{ledger: seen},
				}
			}
			tool, row := service(), service()
			for i, ref := range refs {
				_ = tool.AuditFinding(t.Context(), "The handler returns 404.", ref, tctx)
				err := row.AuditFindingRow(t.Context(), "The handler returns 404.", ref, false, tctx)
				want, got := tool.State.Get("session-grounding"), row.State.Get("session-grounding")
				if got != want {
					t.Errorf("%s %s, finding %d: the row counts %+v, the tool %+v", mode, escalate, i+1, got, want)
				}
				_ = row.AuditFindingRow(t.Context(), "The handler returns 404.", ref, true, tctx)
				if again := row.State.Get("session-grounding"); again != want {
					t.Errorf("%s %s, finding %d counts again after a wait: %+v", mode, escalate, i+1, again)
				}
				if reject := toolrejection.AsToolReject(err); reject != nil && reject.FindingBreakerBlocked != (want.Escalated && mode != grounding.ModeOff) {
					t.Errorf("%s %s, finding %d: blocked by the breaker = %t", mode, escalate, i+1, reject.FindingBreakerBlocked)
				}
			}
			if counted := row.State.Get("session-grounding").TotalWarnings > 0; counted == (mode == grounding.ModeOff) {
				t.Errorf("%s: counted = %t", mode, counted)
			}
		}
	}
}

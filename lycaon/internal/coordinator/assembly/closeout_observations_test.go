package assembly

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSynthesisEvidence struct {
	calls int
	block string
	obs   *modelcall.CloseoutObservations
}

func (s *stubSynthesisEvidence) SynthesisEvidenceForAssembly(context.Context, *api.Session, string, surface.ImplementSessionState) (string, *modelcall.CloseoutObservations) {
	s.calls++
	return s.block, s.obs
}

func TestBuildCompletionMessagesPropagatesAndClearsCloseoutObservations(t *testing.T) {
	engine := &AssemblyEngine{}
	obs := &modelcall.CloseoutObservations{
		ModelChecklist: "- [x] Verified",
		VerificationSummary: &api.CompletionReportVerificationSummary{
			Attempts: []api.CompletionReportVerificationAttempt{{
				CheckRef:        "verify-call-1",
				ToolCallID:      "verify-call-1",
				DisplayName:     "echo ok",
				RunDisposition:  api.VerificationRunDispositionObservation,
				ExecutionState:  api.VerificationExecutionStateExecuted,
				ObservedVerdict: api.VerificationObservedVerdictPassed,
				SourceMatch:     "unknown",
				Coverage:        api.VerificationCoverageUndeclared,
			}},
		},
	}
	src := &stubSynthesisEvidence{block: "synthesis-block", obs: obs}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts:           prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join(testutil.CheckoutRoot(t), "lycaon")}),
		SynthesisEvidence: src,
	}))

	sess := &api.Session{ID: "sess-1", AgentType: "coordinator"}
	history := []api.Message{{ID: "m1", Role: api.MessageRoleUser, Content: "Verify gate.go"}}

	// 1. Single assembly snapshot propagates typed observations onto turnFrame.
	frame := inject.CoordinatorTurnFrame{}
	msgsWithObs, err := engine.BuildCompletionMessages(t.Context(), sess, history, &frame)
	testutil.FailErr(t, "assemble with observations", err)
	if src.calls != 1 {
		t.Fatalf("SynthesisEvidenceForAssembly called %d times, want 1", src.calls)
	}
	if frame.CloseoutObservations != obs {
		t.Fatalf("turnFrame.CloseoutObservations = %+v, want %+v", frame.CloseoutObservations, obs)
	}

	// 2. Identical block with nil observations leaves cache breakpoints unchanged and clears carryover.
	src.obs = nil
	msgsNoObs, err := engine.BuildCompletionMessages(t.Context(), sess, history, &frame)
	testutil.FailErr(t, "assemble without observations", err)
	if frame.CloseoutObservations != nil {
		t.Fatalf("stale CloseoutObservations carried over: %+v", frame.CloseoutObservations)
	}
	if len(msgsWithObs) != len(msgsNoObs) {
		t.Fatalf("message count changed with CloseoutObservations: %d vs %d", len(msgsWithObs), len(msgsNoObs))
	}
	for i := range msgsWithObs {
		if msgsWithObs[i].PromptCacheBreakpoint != msgsNoObs[i].PromptCacheBreakpoint {
			t.Fatalf("cache breakpoint changed at index %d: %v vs %v", i, msgsWithObs[i].PromptCacheBreakpoint, msgsNoObs[i].PromptCacheBreakpoint)
		}
	}

	// 3. Absent inject (empty block) drops observations even if source returns non-nil obs.
	frame.CloseoutObservations = obs
	src.block = ""
	src.obs = obs
	_, err = engine.BuildCompletionMessages(t.Context(), sess, history, &frame)
	testutil.FailErr(t, "assemble with absent inject", err)
	if frame.CloseoutObservations != nil {
		t.Fatalf("absent inject retained CloseoutObservations: %+v", frame.CloseoutObservations)
	}
}

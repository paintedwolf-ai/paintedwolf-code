package batch_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestToWirePhase(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{batch.PhaseDispatch, string(api.CoordinatorBatchPhaseDispatch)},
		{batch.PhaseIntegrate, string(api.CoordinatorBatchPhaseIntegrate)},
		{batch.PhaseSynthesize, string(api.CoordinatorBatchPhaseSynthesize)},
		{batch.PhaseClosed, string(api.CoordinatorBatchPhaseClosed)},
		{batch.PhasePreDispatch, ""},
		{"", ""},
		{"unknown", ""},
	}
	for _, tc := range tests {
		if got := batch.ToWirePhase(tc.in); got != tc.want {
			t.Fatalf("ToWirePhase(%q) = %q want %q", tc.in, got, tc.want)
		}
	}
}

func TestEveryBatchTransitionPublishesItsDeclaredPhase(t *testing.T) {
	t.Parallel()
	steps := []struct {
		event batch.Event
		wire  api.CoordinatorBatchPhase
	}{
		{batch.EventVisibleUserMessage, ""},
		{batch.EventWriterTaskEnqueued, api.CoordinatorBatchPhaseDispatch},
		{batch.EventOverlaysPendingIdle, api.CoordinatorBatchPhaseIntegrate},
		{batch.EventSynthesisReady, api.CoordinatorBatchPhaseSynthesize},
		{batch.EventGroundedSynthesisAccepted, api.CoordinatorBatchPhaseClosed},
	}
	phases := batch.AllPhases()
	if len(phases) != len(steps) {
		t.Fatalf("uncovered batch lifecycle %v", phases)
	}
	seen := map[api.CoordinatorBatchPhase]bool{}
	var vars map[string]any
	for i, step := range steps {
		next, state, changed := batch.ApplyTransition(vars, step.event, 0)
		if !changed || phases[i] != state.Phase || batch.ToWirePhase(state.Phase) != string(step.wire) {
			t.Fatalf("event %v reached %+v, want phase %s and wire %s", step.event, state, phases[i], step.wire)
		}
		if step.wire != "" {
			seen[step.wire] = true
		}
		vars = next
	}
	for _, wire := range api.AllCoordinatorBatchPhaseValues() {
		if !seen[wire] {
			t.Errorf("wire phase %q is unreachable", wire)
		}
	}
}

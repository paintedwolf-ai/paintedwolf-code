package promptloop

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Assembly may choose another surface than the preliminary one.
func TestBindTurnRequestFollowsTheFinalSurface(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		preliminary, final string
		underHost          bool
	}{
		"to the host":   {"implement_investigate", toolcontract.SurfaceAwaitHost, true},
		"from the host": {toolcontract.SurfaceAwaitHost, "implement_investigate", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var announced string
			turn := &modelTurn{
				Context: &promptContext{Deps: ContextDeps{SetPromptTurnSurface: func(_, surface string) { announced = surface }}},
				Tools:   &toolInvocations{},
			}
			st := &promptLoopTurnState{}
			turn.Context.pinTurnSurface(st, "s1", tc.preliminary)
			turn.bindTurnRequest(t.Context(), "s1", "coordinator", st, coordinatorTurnRequest{SurfaceID: tc.final})
			if st.coordinatorFrame.AnsweringUnderHost != tc.underHost || st.turnSurfaceID != tc.final || announced != tc.final {
				t.Fatalf("under host = %v, surface = %q, announced = %q", st.coordinatorFrame.AnsweringUnderHost, st.turnSurfaceID, announced)
			}
		})
	}
}

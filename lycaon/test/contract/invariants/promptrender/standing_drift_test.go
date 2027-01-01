package promptrender

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestStandingDriftFindsAPromptThatCountsWorkers(t *testing.T) {
	t.Parallel()
	// An Ask session keeps its surface under every progress of its workers.
	st := hoststate.CoordinatorState{SessionMode: api.SessionModeAsk, Posture: api.SessionPostureBuild}
	st.TurnProfile = surface.ResolveTurnProfile(st.RunContext, &api.Session{Mode: st.SessionMode, Posture: st.Posture}, nil, st.ImplementState)
	for name, tc := range map[string]struct {
		render func(hoststate.CoordinatorState) (string, error)
		drifts bool
	}{
		"surface only": {render: func(s hoststate.CoordinatorState) (string, error) { return s.TurnProfile.SurfaceID, nil }},
		"counts workers": {drifts: true, render: func(s hoststate.CoordinatorState) (string, error) {
			return fmt.Sprint(s.ImplementState.WorkersInFlight), nil
		}},
	} {
		got, err := standingDrift(st, tc.render)
		if err != nil {
			t.Fatal(err)
		}
		if (len(got) > 0) != tc.drifts {
			t.Errorf("%s: %v", name, got)
		}
	}
}

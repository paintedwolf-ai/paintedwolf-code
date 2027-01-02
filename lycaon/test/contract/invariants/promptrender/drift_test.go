package promptrender

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestProseDriftPreservesASCIIEmptyListSemantics(t *testing.T) {
	t.Parallel()
	// ASCII whitespace around an empty list marker is flagged.
	for _, line := range []string{"-", "  *  ", "\t1.\t", " 12. "} {
		drift := ProseDrift(line)
		if len(drift) != 1 || !strings.Contains(drift[0], "an empty list item") {
			t.Errorf("ProseDrift(%q) = %v, want single empty list item drift", line, drift)
		}
	}
	// Non-ASCII whitespace (e.g. NBSP) did not match Go's RE2 \s and must not be flagged.
	for _, line := range []string{"\u00a0-", "-\u00a0", "\u00a01.\u00a0"} {
		for _, item := range ProseDrift(line) {
			if strings.Contains(item, "an empty list item") {
				t.Errorf("ProseDrift(%q) unexpectedly flagged non-ASCII whitespace as empty list item: %v", line, item)
			}
		}
	}
}

func TestStandingDriftFindsAPromptThatCountsWorkers(t *testing.T) {
	t.Parallel()
	// In Ask mode one surface serves every progress of the workers.
	st := hoststate.CoordinatorState{SessionMode: api.SessionModeAsk, Posture: api.SessionPostureBuild,
		ImplementState: surface.ImplementSessionState{WorkersDelivered: 1, PendingOverlayIDs: []string{"job"}}}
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
		contractcheck.FailErr(t, "standingDrift failed", err)
		if (len(got) > 0) != tc.drifts {
			t.Errorf("%s: %v", name, got)
		}
	}
}

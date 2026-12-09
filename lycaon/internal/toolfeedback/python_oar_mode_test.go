package toolfeedback

import (
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/pkg/api"
)

// For every session mode, plus unset and an undeclared one: read-only
// recovery holds exactly in ask mode, whatever the session posture.
func TestReadOnlyPostureFollowsSessionMode(t *testing.T) {
	modes := append(api.AllSessionModeValues(), "", "undeclared")
	postures := []api.SessionPosture{api.SessionPostureSpec, api.SessionPostureBuild, api.SessionPostureOrchestrate, api.SessionPostureVet, ""}
	for _, mode := range modes {
		for _, posture := range postures {
			gc := oar.NewGuardContext()
			gc.Session.SessionMode = string(mode)
			gc.Session.SessionPosture = string(posture)
			if got := isReadOnlyPosture(gc, nil); got != (mode == api.SessionModeAsk) {
				t.Fatalf("mode %q posture %q: read-only = %v", mode, posture, got)
			}
		}
	}
}

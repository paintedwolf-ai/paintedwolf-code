package promptrender_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestPythonRoutingRespectsAskProfileOwnership(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	states, err := hoststate.WorkerStates(t.Context())
	contractcheck.FailErr(t, "load worker matrix states", err)
	for _, profile := range []struct {
		overlay string
		agent   string
		python  toolreach.Status
	}{
		{"stock", "code-reviewer", toolreach.Callable},
		{"own-implement-egress-only", "implementer", toolreach.Absent},
	} {
		for _, posture := range []api.SessionPosture{api.SessionPostureBuild, api.SessionPostureSpec} {
			t.Run(profile.overlay+"/"+string(posture), func(t *testing.T) {
				index := slices.IndexFunc(states, func(state hoststate.WorkerState) bool {
					return !state.Excluded && state.Overlay.ID == profile.overlay && state.AgentID == profile.agent &&
						state.Posture == posture && state.ParentSessionMode == api.SessionModeAsk && !state.ParentUpgradedAskToAgent &&
						state.BranchView == hoststate.BranchMainGit && state.RootCount == 1 && state.Loading == hoststate.WorkerLoadingStickyOnly &&
						state.WebSearch && !state.Vision && !state.CommandExternalHidden &&
						state.ApprovalPosture == gate.PostureBalanced && state.TempState == hoststate.TempNone
				})
				if index < 0 {
					t.Fatalf("no matching Ask worker in %s", profile.overlay)
				}
				state := states[index]
				auth, err := hoststate.FreezeWorkerAuthority(t.Context(), state)
				contractcheck.FailErr(t, "project Ask worker authority", err)
				command, python := auth.Reach.Status("command"), auth.Reach.Status("python")
				if command != toolreach.Callable || python != profile.python {
					t.Fatalf("%s: command=%v, python=%v, want callable command and python=%v", state.ID, command, python, profile.python)
				}
			})
		}
	}
}

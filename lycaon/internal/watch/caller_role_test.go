package watch

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// For every bundled tool profile: a call is a worker's exactly when no
// catalog agent declaring the coordinator role runs on that profile.
func TestWorkerProfileFollowsDeclaredCoordinatorRole(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "agentdef.LoadEffective failed", err)
	coordinatorProfiles := map[string]bool{}
	for _, agent := range agents {
		if slices.Contains(agent.TopologyRoles, agentdef.TopologyRoleCoordinator) {
			coordinatorProfiles[agent.ToolProfile] = true
		}
	}
	want := map[string]bool{"": false, "profile-the-catalog-does-not-know": true}
	for _, p := range profiles {
		want[p.ID] = !coordinatorProfiles[p.ID]
	}
	for profile, worker := range want {
		if got := workerProfile(profile); got != worker {
			t.Errorf("workerProfile(%q) = %v, want %v", profile, got, worker)
		}
	}
}

package surface_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// For every catalog agent, an unset agent and an unknown one, root and child:
// a session is a coordinator session exactly when its agent declares the
// coordinator role; a parent is a root that is a coordinator session or names
// no agent.
func TestCoordinatorSessionFollowsDeclaredRole(t *testing.T) {
	agents, err := agentdef.LoadEffective()
	testutil.FailErr(t, "agentdef.LoadEffective failed", err)
	declares := map[string]bool{"": false, "agent-the-catalog-does-not-know": false}
	for _, agent := range agents {
		declares[agent.ID] = slices.Contains(agent.TopologyRoles, agentdef.TopologyRoleCoordinator)
	}
	for agent, coordinator := range declares {
		for _, parent := range []string{"", "parent-1"} {
			sess := &api.Session{ID: "s", AgentType: agent, ParentSessionID: parent}
			if got := surface.IsCoordinatorSession(sess); got != coordinator {
				t.Errorf("agent %q parent %q: IsCoordinatorSession = %v, want %v", agent, parent, got, coordinator)
			}
			if got := surface.IsCoordinatorParent(sess); got != ((coordinator || agent == "") && parent == "") {
				t.Errorf("agent %q parent %q: IsCoordinatorParent = %v", agent, parent, got)
			}
		}
	}
	if surface.IsCoordinatorSession(nil) || surface.IsCoordinatorParent(nil) {
		t.Error("nil session classified as coordinator")
	}
}

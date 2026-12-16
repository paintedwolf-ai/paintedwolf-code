package agentdef

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDispatchRolesFollowEffectiveCatalogAcrossAgentAndToolProfile(t *testing.T) {
	profiles, err := LoadEffective()
	testutil.FailErr(t, "load agent catalog", err)
	coordinator, err := CoordinatorAgent()
	testutil.FailErr(t, "resolve root agent", err)
	byTool := map[string][]string{}
	coordinators := 0
	for _, profile := range profiles {
		tool := strings.TrimSpace(profile.ToolProfile)
		if tool != "" {
			byTool[tool] = append(byTool[tool], profile.TopologyRoles...)
		}
		for _, role := range TopologyRoles() {
			want := slices.Contains(profile.TopologyRoles, role)
			if DeclaresTopologyRole(profile.ID, role) != want {
				t.Errorf("agent %q role %q disagrees with catalog", profile.ID, role)
			}
		}
		if slices.Contains(profile.TopologyRoles, TopologyRoleCoordinator) {
			coordinators++
			if coordinator != profile.ID || !IsCoordinator(profile.ID) {
				t.Errorf("coordinator %q does not match declared %q", coordinator, profile.ID)
			}
		}
	}
	if coordinators != 1 {
		t.Fatalf("expected one root agent, found %d", coordinators)
	}
	// More than one agent can name the same tool profile.
	for tool, declared := range byTool {
		for _, role := range TopologyRoles() {
			if ToolProfileServesRole(tool, role) != slices.Contains(declared, role) {
				t.Errorf("profile %q role %q disagrees with its agents", tool, role)
			}
		}
	}
	for _, role := range TopologyRoles() {
		if ToolProfileServesRole("", role) || ToolProfileServesRole("absent-profile", role) {
			t.Errorf("unbound profile gained role %q", role)
		}
	}
	for _, roles := range []string{"[unknown]", "[coordinator, unknown]", "['']"} {
		if _, err := Parse([]byte("id: fixture\ntool_profile: fixture\ntopology_roles: " + roles + "\n")); err == nil {
			t.Errorf("accepted undeclared topology roles %s", roles)
		}
	}
}

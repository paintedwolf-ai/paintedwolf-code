package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestMetadataProfileScratchWriteAllowed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	ro, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	if err != nil {
		t.Fatalf("NewCommandEffects(read_only): %v", err)
	}
	rw, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	if err != nil {
		t.Fatalf("NewCommandEffects(read_only, mutation): %v", err)
	}

	profiles := []sandbox.ToolProfile{
		{ID: "explore_readonly", CommandEffects: ro, DenyTools: []string{"write"}},
		{ID: "mutation_write_denied", CommandEffects: rw, DenyTools: []string{"write"}},
		{ID: "implement", CommandEffects: rw},
		{ID: "coordinator", CommandEffects: rw},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	policy := toolprofiles.NewProfilePolicyEngine(boundary)
	exec := NewExecutor(policy, tools.NewDefaultRegistry(), toolprofiles.DefaultToolProfileID)

	cases := []struct {
		name   string
		filter platform.ToolFilter
		want   bool
	}{
		{name: "explore_readonly denied", filter: platform.ToolFilter{ProfileID: "explore_readonly"}, want: false},
		{name: "mutation profile with explicit write deny denied", filter: platform.ToolFilter{ProfileID: "mutation_write_denied"}, want: false},
		{name: "coordinator implement_routing denied", filter: platform.ToolFilter{ProfileID: "coordinator", SurfaceID: "implement_routing"}, want: false},
		{name: "coordinator implement_investigate allowed", filter: platform.ToolFilter{ProfileID: "coordinator", SurfaceID: "implement_investigate"}, want: true},
		{name: "implement allowed", filter: platform.ToolFilter{ProfileID: "implement"}, want: true},
		{name: "unknown profile fails closed", filter: platform.ToolFilter{ProfileID: "nonexistent"}, want: false},
		{name: "empty profile fails closed", filter: platform.ToolFilter{ProfileID: ""}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := exec.Metadata.ProfileScratchWriteAllowed(ctx, tc.filter); got != tc.want {
				t.Fatalf("ProfileScratchWriteAllowed(%+v) = %t, want %t", tc.filter, got, tc.want)
			}
		})
	}
}

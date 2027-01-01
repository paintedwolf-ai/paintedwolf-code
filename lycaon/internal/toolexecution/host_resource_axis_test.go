package toolexecution

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/tools"
)

// Host-resource resolution stamps ToolContext before the socket and direct-IP
// preflights read it; otherwise they resolve against an empty host-resource set.
func TestHostResourceResolutionStampsContextBeforeConnectionPreflight(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	executor.Network.SetHostResourceConnectionSource(func(
		_ context.Context, ids []string, _ hostresources.ProjectContext, _ []hostresources.ExecutionSurface,
	) (hostresources.ActionResolution, []string) {
		states := map[string]hostresources.State{}
		for _, id := range ids {
			states[id] = hostresources.State{ID: id, Family: "containers.local"}
		}
		return hostresources.ActionResolution{
			States:    states,
			Families:  []string{"containers.local"},
			Ask:       []string{"docker"},
			PathExtra: []string{"/Applications/Vendor.app/Contents/Resources/bin"},
		}, nil
	})

	args := map[string]any{
		"command":            "docker ps",
		"capability_request": map[string]any{"host_resources": []any{"docker"}},
	}
	_, merged, stamped, err := executor.ReviewProgramCallCapabilities(
		context.Background(), "command", "implement", args, tools.ToolContext{},
	)
	if err != nil {
		t.Fatalf("ReviewProgramCallCapabilities: %v", err)
	}
	if !slices.Equal(stamped.Host.HostResources, []string{"docker"}) {
		t.Fatalf("HostResources = %v, want [docker]", stamped.Host.HostResources)
	}
	if !slices.Equal(stamped.Host.HostResourceFamilies, []string{"containers.local"}) {
		t.Fatalf("HostResourceFamilies = %v, want [containers.local]", stamped.Host.HostResourceFamilies)
	}
	if !slices.Equal(stamped.Host.HostResourceAsk, []string{"docker"}) {
		t.Fatalf("HostResourceAsk = %v, want [docker]", stamped.Host.HostResourceAsk)
	}
	if !slices.Equal(stamped.Host.HostResourcePathExtra, []string{"/Applications/Vendor.app/Contents/Resources/bin"}) {
		t.Fatalf("HostResourcePathExtra = %v, want resolved install directory", stamped.Host.HostResourcePathExtra)
	}
	if _, ok := merged["capability_request"]; !ok {
		t.Fatal("merged args lost capability_request before connection preflight reads it")
	}
}

// Network approval does not satisfy an independent host-resource approval.
func TestHostResourceAskSurvivesNetworkApproval(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	tc := tools.ToolContext{}
	resolution := &hostresources.ActionResolution{
		States:   map[string]hostresources.State{"docker": {ID: "docker", Family: "containers.local"}},
		Families: []string{"containers.local"},
		Ask:      []string{"docker"},
	}
	applyHostResourceResolution(&tc, resolution)

	// Applying approved socket and direct-IP preflight results updates only network axes.
	applySocketPreflight(executor.Capabilities, &tc, &socketCapabilityPreflightResult{
		SocketGrants: []confine.SocketGrant{{
			ApprovedPath: "/var/run/docker.sock",
			ResolvedPath: "/var/run/docker.sock",
		}},
		ApprovalSatisfied: true,
	})
	applyDirectIPPreflight(executor.Capabilities, &tc, &directIPCapabilityPreflightResult{
		Requested:  true,
		Authorized: true,
		Declared:   []string{"https://registry.example.test"},
	}, map[string]any{})

	if !tc.Direct.DirectIPAuthorized || len(tc.Socket.SocketGrants) != 1 {
		t.Fatalf("network preflight grants were not applied: direct=%v sockets=%v", tc.Direct.DirectIPAuthorized, tc.Socket.SocketGrants)
	}
	if !slices.Equal(tc.Host.HostResourceAsk, []string{"docker"}) {
		t.Fatalf("HostResourceAsk = %v, want [docker] untouched by network approvals", tc.Host.HostResourceAsk)
	}
	if !slices.Equal(tc.Host.HostResources, []string{"docker"}) || !slices.Equal(tc.Host.HostResourceFamilies, []string{"containers.local"}) {
		t.Fatalf("host resource axes mutated by network approvals: resources=%v families=%v", tc.Host.HostResources, tc.Host.HostResourceFamilies)
	}
}

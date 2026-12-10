package hitl_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/socketref"
)

func TestGrantKeyVariesWithSocketAndDirectBoundary(t *testing.T) {
	base := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "true"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: "/proj",
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.Contained{
				FSJailed: true,
				Egress:   hitl.ContainedEgressProxy,
				Roots:    []string{"/proj"},
			},
		},
	}
	k0 := hitl.GrantKey(base).String()

	withSockets := base
	withSockets.Sockets.SocketGrants = []confine.SocketGrant{{
		ApprovedPath: "/run/a.sock", ResolvedPath: "/run/a.sock",
		Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "service-a"},
	}}
	if hitl.GrantKey(withSockets).String() == k0 {
		t.Fatal("socket boundary must change GrantKey")
	}

	otherSocket := withSockets
	otherSocket.Sockets.SocketGrants = []confine.SocketGrant{{
		ApprovedPath: "/run/b.sock", ResolvedPath: "/run/b.sock",
		Binding: socketref.Binding{Enforcement: socketref.RetainedObject, ID: "service-b"},
	}}
	if hitl.GrantKey(otherSocket).String() == hitl.GrantKey(withSockets).String() {
		t.Fatal("a different socket boundary must change GrantKey")
	}

	displayOnly := base
	displayOnly.Execution.Contained.SocketPathsDigest = "display-digest"
	displayOnly.Execution.Contained.SocketCount = 1
	if hitl.GrantKey(displayOnly).String() != k0 {
		t.Fatal("socket display projection must not create grant authority")
	}

	direct := base
	direct.Execution.Contained.Egress = hitl.ContainedEgressDirectIP
	direct.Execution.Contained.DirectIP = true
	if hitl.GrantKey(direct).String() == k0 {
		t.Fatal("direct IP must change GrantKey")
	}

	// Order-stable roots: same set different order keeps key.
	reordered := base
	reordered.Execution.Contained.Roots = []string{"/b", "/a"}
	same := base
	same.Execution.Contained.Roots = []string{"/a", "/b"}
	if hitl.GrantKey(reordered).String() != hitl.GrantKey(same).String() {
		t.Fatal("root order must not change GrantKey")
	}

	withCapability := base
	withCapability.Resources.HostResources = []string{"local-db"}
	if hitl.GrantKey(withCapability).String() == k0 {
		t.Fatal("resolved host-resource ids must change GrantKey")
	}
	reorderedHostResources := base
	reorderedHostResources.Resources.HostResources = []string{"docker", "local-db", "docker"}
	sameHostResources := base
	sameHostResources.Resources.HostResources = []string{"local-db", "docker"}
	if hitl.GrantKey(reorderedHostResources).String() != hitl.GrantKey(sameHostResources).String() {
		t.Fatal("host-resource identity must be set-stable")
	}

	withFamily := withCapability
	withFamily.Resources.HostResourceFamilies = []string{"data-tools"}
	if hitl.GrantKey(withFamily).String() == hitl.GrantKey(withCapability).String() {
		t.Fatal("host-resource family must change policy-relevant action identity")
	}

	withTypedPermit := base
	withTypedPermit.Execution.Contained.BoundaryPermits = []hitl.BoundaryPermit{{
		Kind: "local_service.named_pipe", Digest: "pipe-a", Count: 1,
	}}
	otherTypedPermit := withTypedPermit
	otherTypedPermit.Execution.Contained.BoundaryPermits = []hitl.BoundaryPermit{{
		Kind: "local_service.unix_socket", Digest: "pipe-a", Count: 1,
	}}
	if hitl.GrantKey(withTypedPermit).String() != hitl.GrantKey(otherTypedPermit).String() {
		t.Fatal("typed permits changed GrantKey")
	}
}

func TestContainedFromConfinementProjectsSocketAndDirect(t *testing.T) {
	c := &confine.Confinement{
		Roots: []string{"/proj"},
		SocketGrants: []confine.SocketGrant{
			{ApprovedPath: "/tmp/a.sock", ResolvedPath: "/tmp/a.sock"},
		},
		Network: confine.NetworkDirectIP,
	}
	got := hitl.ContainedFromConfinement(c, true)
	if !got.FSJailed || !got.DirectIP || got.Egress != hitl.ContainedEgressDirectIP {
		t.Fatalf("unexpected Contained: %+v", got)
	}
	if !got.LoopbackAccess {
		t.Fatalf("LoopbackAccess must reflect direct localhost authority: %+v", got)
	}
	if got.SocketCount != 1 || got.SocketPathsDigest == "" {
		t.Fatalf("socket projection missing: %+v", got)
	}
	if got.SocketPathsDigest != confine.SocketPathsDigest(c.SocketGrants) {
		t.Fatalf("digest mismatch: %q vs %q", got.SocketPathsDigest, confine.SocketPathsDigest(c.SocketGrants))
	}
	permitCount := 0
	for _, permit := range got.BoundaryPermits {
		permitCount += permit.Count
	}
	if permitCount != 2 {
		t.Fatalf("generalized permits missing: %+v", got.BoundaryPermits)
	}
}

func TestContainedLoopbackAccessMatchesNetworkAuthority(t *testing.T) {
	for _, tc := range []struct {
		name    string
		network confine.NetworkMode
		want    bool
	}{
		{name: "proxy", network: confine.NetworkProxyOnly},
		{name: "deny", network: confine.NetworkDeny},
		{name: "direct", network: confine.NetworkDirectIP, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := hitl.ContainedFromConfinement(&confine.Confinement{
				Roots: []string{"/proj"}, Network: tc.network,
			}, true)
			if got.LoopbackAccess != tc.want {
				t.Fatalf("LoopbackAccess=%v want %v", got.LoopbackAccess, tc.want)
			}
		})
	}
}

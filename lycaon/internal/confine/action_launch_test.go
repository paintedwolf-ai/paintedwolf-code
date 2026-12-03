package confine

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
)

func TestActionLaunchIdentityRetainsExactTypedFacts(t *testing.T) {
	for _, field := range []string{"boundary slice", "action slice", "loopback admission", "rule pointer", "raw command", "raw boundary"} {
		t.Run(field, func(t *testing.T) {
			boundary := &Confinement{HostExecution: true, Roots: []string{"/synthetic-root"}, ProjectID: "\xff"}
			identity := EgressCommand{SessionID: "synthetic-session", CommandLine: "\xff", DeclaredHosts: []string{"fixture.invalid"}, OwnedLoopbackPorts: []uint16{8123}, UserRule: &EgressUserRule{Pattern: "exact"}}
			lease, err := BindAction(boundary, identity)
			if err != nil {
				t.Fatalf("bind actual action: %v", err)
			}
			defer lease.Close(context.Background())
			if err := lease.ValidateLaunch(t.Context(), boundary, identity); err != nil {
				t.Fatalf("unchanged typed action refused: %v", err)
			}
			switch field {
			case "boundary slice":
				boundary.Roots[0] = "/different-root"
			case "action slice":
				identity.DeclaredHosts[0] = "different.invalid"
			case "loopback admission":
				identity.OwnedLoopbackPorts[0] = 8124
			case "rule pointer":
				identity.UserRule.Pattern = "different"
			case "raw command":
				identity.CommandLine = "\xfe"
			case "raw boundary":
				boundary.ProjectID = "\xfe"
			}
			if lease.ValidateLaunch(t.Context(), boundary, identity) == nil {
				t.Fatal("changed typed action retained authority")
			}
		})
	}
}

func TestActionLaunchNoNetworkLeaseAndClosure(t *testing.T) {
	identity := EgressCommand{SessionID: "synthetic-session"}
	lease, err := BindAction(nil, identity)
	if err != nil {
		t.Fatalf("bind unmediated action: %v", err)
	}
	if err := lease.ValidateLaunch(t.Context(), nil, identity); err != nil {
		t.Fatalf("unmediated action required invented egress: %v", err)
	}
	lease.Close(context.Background())
	if lease.ValidateLaunch(t.Context(), nil, identity) == nil {
		t.Fatal("closed action retained launch authority")
	}
}

func TestRejectedSecondBindActionPreservesActiveConfinement(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "pw-rebind-") //nolint:usetesting // Socket paths must stay short.
	if err != nil {
		t.Fatalf("mkdir short temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(dir, "state"))

	sockPath := filepath.Join(dir, "srv.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	captured, err := socketref.Capture(sockPath)
	if err != nil {
		t.Fatalf("capture socket: %v", err)
	}
	defer captured.Close()

	canonical := fspath.CanonicalPath(sockPath)
	c := &Confinement{
		ProjectID: "proj-rebind",
		Roots:     []string{dir},
		Network:   NetworkDeny,
		SocketGrants: []SocketGrant{{
			ApprovedPath: canonical,
			ResolvedPath: canonical,
			Binding:      captured.Binding(),
		}},
	}
	firstCmd := EgressCommand{
		ProjectID:     "proj-rebind",
		SessionID:     "chat-1",
		RootSessionID: "chat-1",
		ToolName:      "command",
		CommandLine:   "first",
	}
	lease, err := BindAction(c, firstCmd)
	if err != nil {
		t.Fatalf("first BindAction: %v", err)
	}
	defer lease.Close(context.Background())

	// Also attach an own-socket entry on the active confinement to verify it
	// survives a rejected second BindAction call untouched.
	ownCaptured, err := socketref.Capture(sockPath)
	if err != nil {
		t.Fatalf("capture own socket: %v", err)
	}
	defer ownCaptured.Close()
	c.OwnSockets = []OwnSocket{{Path: canonical, Binding: ownCaptured.Binding()}}
	c.socketEndpoints[socketEndpointKey(ownCaptured.Binding(), "unix")] = canonical

	ref, _ := SocketEndpointReferences(canonical)
	wantArgs, _, err := ResolveSocketArguments(c, []string{ref}, nil)
	if err != nil {
		t.Fatalf("ResolveSocketArguments before rebind: %v", err)
	}
	wantOwner := c.sessionSocketOwner
	wantEndpointsLen := len(c.socketEndpoints)
	wantOwnLen := len(c.OwnSockets)

	if _, err := BindAction(c, EgressCommand{ProjectID: "proj-other", SessionID: "chat-2"}); err == nil {
		t.Fatal("second BindAction on already-bound confinement unexpectedly succeeded")
	}

	if c.sessionSocketOwner != wantOwner {
		t.Fatalf("sessionSocketOwner mutated on rejected rebind: got %+v, want %+v", c.sessionSocketOwner, wantOwner)
	}
	if len(c.socketEndpoints) != wantEndpointsLen {
		t.Fatalf("socketEndpoints mutated on rejected rebind: got %d, want %d", len(c.socketEndpoints), wantEndpointsLen)
	}
	if len(c.OwnSockets) != wantOwnLen {
		t.Fatalf("OwnSockets mutated on rejected rebind: got %d, want %d", len(c.OwnSockets), wantOwnLen)
	}
	gotArgs, _, err := ResolveSocketArguments(c, []string{ref}, nil)
	if err != nil {
		t.Fatalf("ResolveSocketArguments after rejected rebind failed: %v", err)
	}
	if len(gotArgs) != 1 || gotArgs[0] != wantArgs[0] {
		t.Fatalf("resolved arg after rejected rebind = %v, want %v", gotArgs, wantArgs)
	}
}

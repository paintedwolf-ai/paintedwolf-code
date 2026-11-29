package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestControlPlaneReadPermitAppliesToOneConfinedLaunch(t *testing.T) {
	self := requireLiveBoundary(t)
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	target, sibling := filepath.Join(state, "target"), filepath.Join(state, "sibling")
	testutil.FailErr(t, "seed reviewed file", os.WriteFile(target, []byte("approved"), 0o600))
	testutil.FailErr(t, "seed sibling file", os.WriteFile(sibling, []byte("protected"), 0o600))
	roots := liveBoundaryRoots(t.TempDir())
	scope := confine.ControlPlaneAccessScope{Roots: roots}
	binding, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, scope)
	testutil.FailErr(t, "bind protected read", err)
	identity := confine.ControlPlaneInvocation{ProjectID: "fixture", SessionID: "session", ToolCallID: "call"}
	permit, err := confine.NewControlPlanePermit(binding, identity)
	testutil.FailErr(t, "issue one-use review", err)
	c := confine.Confinement{
		Roots: roots, ControlPlanePermits: []*confine.ControlPlanePermit{permit}, Network: confine.NetworkDeny,
	}
	command := confine.EgressCommand{
		ProjectID: identity.ProjectID, SessionID: identity.SessionID, ToolCallID: identity.ToolCallID,
	}
	foreign := command
	foreign.ToolCallID = "different-call"
	if _, err := confine.BindAction(&c, foreign); err == nil {
		t.Fatal("the review applied to a different call")
	}

	lease, err := confine.BindAction(&c, command)
	testutil.FailErr(t, "bind reviewed command", err)
	defer lease.Close(t.Context())
	script := `set -eu
		cat "$1"
		if cat "$2" 2>/dev/null; then exit 91; fi
		if printf changed > "$1" 2>/dev/null; then exit 92; fi
	`
	cmd, closeCommand, err := confine.Command(t.Context(), self, "/bin/sh",
		[]string{"-c", script, "one-use-reader", target, sibling}, c)
	testutil.FailErr(t, "build reviewed command", err)
	out, err := cmd.Output()
	closeCommand()
	if err != nil || string(out) != "approved" {
		t.Fatalf("reviewed read output=%q error=%v", out, err)
	}
	replay := confine.Confinement{
		Roots: roots, ControlPlanePermits: []*confine.ControlPlanePermit{permit}, Network: confine.NetworkDeny,
	}
	if _, err := confine.BindAction(&replay, command); err == nil {
		t.Fatal("the same review applied to a second launch")
	}
}

func TestControlPlaneWritePermitDoesNotAuthorizeReading(t *testing.T) {
	self := requireLiveBoundary(t)
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	target, sibling := filepath.Join(state, "target"), filepath.Join(state, "sibling")
	testutil.FailErr(t, "seed reviewed file", os.WriteFile(target, []byte("original"), 0o600))
	testutil.FailErr(t, "seed sibling file", os.WriteFile(sibling, []byte("protected"), 0o600))
	root := fspath.CanonicalPath(t.TempDir())
	roots := liveBoundaryRoots(root)
	scope := confine.ControlPlaneAccessScope{Roots: roots}
	binding, err := confine.CaptureControlPlaneAccess(target, confine.AccessWrite, scope)
	testutil.FailErr(t, "bind protected write", err)
	identity := confine.ControlPlaneInvocation{ProjectID: "fixture", SessionID: "session", ToolCallID: "write"}
	permit, err := confine.NewControlPlanePermit(binding, identity)
	testutil.FailErr(t, "issue one-use write", err)
	c := confine.Confinement{
		Roots: roots, ControlPlanePermits: []*confine.ControlPlanePermit{permit}, Network: confine.NetworkDeny,
	}
	lease, err := confine.BindAction(&c, confine.EgressCommand{
		ProjectID: identity.ProjectID, SessionID: identity.SessionID, ToolCallID: identity.ToolCallID,
	})
	testutil.FailErr(t, "bind reviewed command", err)
	defer lease.Close(t.Context())
	script := `set -eu
		if cat "$1" 2>/dev/null; then exit 91; fi
		if (printf wrong > "$2") 2>/dev/null; then exit 92; fi
		if ln "$1" "$3" 2>/dev/null; then exit 93; fi
		printf reviewed > "$1"
	`
	cmd, closeCommand, err := confine.Command(t.Context(), self, "/bin/sh",
		[]string{"-c", script, "one-use-writer", target, sibling, filepath.Join(root, "export")}, c)
	testutil.FailErr(t, "build write-only command", err)
	out, err := cmd.CombinedOutput()
	closeCommand()
	if err != nil {
		t.Fatalf("reviewed write output=%q error=%v", out, err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "reviewed" {
		t.Fatalf("target content=%q error=%v", data, err)
	}
	if data, err := os.ReadFile(sibling); err != nil || string(data) != "protected" {
		t.Fatalf("sibling content=%q error=%v", data, err)
	}
}

func TestControlPlaneCreationCannotReplaceEntryAfterBinding(t *testing.T) {
	self := requireLiveBoundary(t)
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", state)
	target := filepath.Join(state, "new")
	roots := liveBoundaryRoots(t.TempDir())
	scope := confine.ControlPlaneAccessScope{Roots: roots}
	binding, err := confine.CaptureControlPlaneAccess(target, confine.AccessWrite, scope)
	testutil.FailErr(t, "bind absence", err)
	identity := confine.ControlPlaneInvocation{SessionID: "session", ToolCallID: "create"}
	permit, err := confine.NewControlPlanePermit(binding, identity)
	testutil.FailErr(t, "issue a creation review", err)
	c := confine.Confinement{
		Roots: roots, ControlPlanePermits: []*confine.ControlPlanePermit{permit}, Network: confine.NetworkDeny,
	}
	lease, err := confine.BindAction(&c, confine.EgressCommand{SessionID: identity.SessionID, ToolCallID: identity.ToolCallID})
	testutil.FailErr(t, "bind creation command", err)
	defer lease.Close(t.Context())
	testutil.FailErr(t, "publish somebody else's file", os.WriteFile(target, []byte("existing"), 0o600))
	_, cleanup, err := confine.Command(t.Context(), self, "/bin/true", nil, c)
	cleanup()
	if err == nil {
		t.Fatal("a changed entry was admitted to the confined launch")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "existing" {
		t.Fatalf("changed entry contents=%q error=%v", data, err)
	}
}

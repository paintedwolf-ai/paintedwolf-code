package confine_test

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDefaultConfinementRejectsSocketConflictAndCap(t *testing.T) {
	admissiontest.Enable(t)
	dir := shortTempDir(t)
	a := filepath.Join(dir, "a.sock")
	ga := socketGrant(t, a)

	c, ok := confine.DefaultConfinement(confine.Request{
		Roots: []string{dir},
		SocketGrants: []confine.SocketGrant{
			ga,
			{ApprovedPath: a, ResolvedPath: filepath.Join(dir, "other.sock")},
		},
	})
	if ok || c != nil {
		t.Fatalf("conflicting grants must reject request: ok=%v c=%v", ok, c)
	}

	grants := make([]confine.SocketGrant, 0, confine.MaxSocketGrants+1)
	for i := 0; i < confine.MaxSocketGrants+1; i++ {
		grants = append(grants, socketGrant(t, filepath.Join(dir, fmt.Sprintf("s%d.sock", i))))
	}
	c, ok = confine.DefaultConfinement(confine.Request{Roots: []string{dir}, SocketGrants: grants})
	if ok || c != nil {
		t.Fatalf("over-cap grants must reject request: ok=%v", ok)
	}
}

func TestSocketPathsDigestStable(t *testing.T) {
	g1 := []confine.SocketGrant{
		{ApprovedPath: "/b", ResolvedPath: "/b"},
		{ApprovedPath: "/a", ResolvedPath: "/a"},
	}
	g2 := []confine.SocketGrant{
		{ApprovedPath: "/a", ResolvedPath: "/a"},
		{ApprovedPath: "/b", ResolvedPath: "/b"},
	}
	if confine.SocketPathsDigest(g1) == "" || confine.SocketPathsDigest(g1) != confine.SocketPathsDigest(g2) {
		t.Fatalf("digest must be order-stable: %q vs %q", confine.SocketPathsDigest(g1), confine.SocketPathsDigest(g2))
	}
	g3 := []confine.SocketGrant{{ApprovedPath: "/a", ResolvedPath: "/other"}}
	if confine.SocketPathsDigest(g1) == confine.SocketPathsDigest(g3) {
		t.Fatal("different resolved path must change digest")
	}
}

func TestFailClosedBrokerStartup(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	confinetest.FailBrokerStartup(t, os.ErrInvalid)

	c, ok := confine.DefaultConfinement(confine.Request{Roots: []string{t.TempDir()}})
	testutil.RequireConfinement(t, confine.Available())
	if !ok || c == nil {
		t.Fatal("confinement must still apply under broker failure")
	}
	if _, err := confine.BindAction(c, confine.EgressCommand{ToolCallID: "failure-test"}); err == nil {
		t.Fatal("broker failure must refuse the action lease")
	}
	deg, yes := confine.EgressDegradedState()
	if !yes || deg.Reason == "" {
		t.Fatalf("degraded state missing: yes=%v deg=%+v", yes, deg)
	}

	confinetest.StartBroker(t)
	if _, degraded := confine.EgressDegradedState(); degraded {
		t.Fatal("broker recovery retained the startup failure")
	}
	lease, err := confine.BindAction(c, confine.EgressCommand{ToolCallID: "recovery-test"})
	testutil.FailErr(t, "bind recovered egress broker", err)
	lease.Close(t.Context())
}

func TestDirectIPRequestSelectsDirectMode(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	testutil.RequireConfinement(t, confine.Available())
	c, ok := confine.DefaultConfinement(confine.Request{
		Roots:  []string{t.TempDir()},
		Egress: confine.EgressDirectIP,
	})
	if !ok || c == nil || c.Network != confine.NetworkDirectIP {
		t.Fatalf("EgressDirectIP must select NetworkDirectIP: ok=%v c=%+v", ok, c)
	}
	if c.ProxyAddr != "" || c.LineageID != "" {
		t.Fatalf("direct IP must not wire a mediation address: %+v", c)
	}
	if confine.NetworkLabel(c.Network) != "direct_ip" {
		t.Fatalf("NetworkLabel=%q", confine.NetworkLabel(c.Network))
	}
}

func TestDefaultConfinementCredentialStorePropagation(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	testutil.RequireConfinement(t, confine.Available())
	dir := t.TempDir()
	c, ok := confine.DefaultConfinement(confine.Request{
		Roots:           []string{dir},
		CredentialStore: true,
	})
	if !ok || c == nil || !c.CredentialStore.Granted {
		t.Fatalf("DefaultConfinement CredentialStore = (%v, %+v)", ok, c)
	}
	b := confine.BoundaryOf(c)
	if !b.CredentialStore {
		t.Fatalf("BoundaryOf CredentialStore = %+v", b)
	}
	r := confine.ReportOf(b)
	if !r.CredentialStore {
		t.Fatalf("ReportOf CredentialStore = %+v", r)
	}

	hostConf, ok := confine.DefaultConfinement(confine.Request{
		Roots:           []string{dir},
		HostExecution:   true,
		CredentialStore: true,
	})
	if !ok || hostConf == nil || hostConf.CredentialStore.Granted {
		t.Fatalf("HostExecution must not set CredentialStore: ok=%v c=%+v", ok, hostConf)
	}
	if confine.BoundaryOf(hostConf).CredentialStore {
		t.Fatal("HostExecution boundary must not set CredentialStore")
	}
}

// shortTempDir stays within the socket path limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lyc-sb-") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "mkdir temp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func socketGrant(t *testing.T, path string) confine.SocketGrant {
	t.Helper()
	listenUnix(t, path)
	resolved, err := filepath.EvalSymlinks(path)
	testutil.FailErr(t, "EvalSymlinks", err)
	ctx, scope := socketref.WithScope(t.Context())
	t.Cleanup(scope.Close)
	grant, err := confine.CaptureSocketGrant(ctx, confine.SocketGrant{ApprovedPath: path, ResolvedPath: resolved})
	testutil.FailErr(t, "capture reviewed command socket", err)
	return grant
}

func listenUnix(t *testing.T, path string) net.Listener {
	t.Helper()
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(path)
	})
	return ln
}

//go:build darwin || linux

package mcp

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// ruledServer is one real local server of a project whose rules can change.
type ruledServer struct {
	pool  *ConnectionPool
	scope CallScope
	entry MCPProviderEntry
	rules atomic.Pointer[confine.WriteRules]
}

func newRuledServer(t *testing.T) *ruledServer {
	t.Helper()
	root := fspath.CanonicalPath(t.TempDir())
	reg, err := NewRuntime(RuntimeOptions{Connector: SDKConnector{}})
	testutil.FailErr(t, "create runtime", err)
	t.Cleanup(func() { _ = reg.Connections.Close() })
	s := &ruledServer{
		pool: reg.Connections, scope: ProjectScope("project", root, []string{root}),
		entry: MCPProviderEntry{ID: "fixture", Command: buildFakeStdioServer(t), Enabled: true},
	}
	s.rules.Store(&confine.WriteRules{})
	s.pool.SetProjectWriteRules(func(context.Context, string, string, []string) confine.WriteRules { return *s.rules.Load() })
	return s
}

func (s *ruledServer) writes(t *testing.T, name string) bool {
	t.Helper()
	sess, err := s.pool.ensureSession(t.Context(), s.scope, s.entry)
	testutil.FailErr(t, "start the server", err)
	path := filepath.Join(s.scope.ProjectDir, name)
	_ = os.Remove(path)
	res, err := sess.CallTool(t.Context(), "write", map[string]any{"path": path, "message": "written"})
	testutil.FailErr(t, "call the server", err)
	_, statErr := os.Stat(path)
	if res.IsError == (statErr == nil) {
		t.Fatalf("the server reports error=%t for %s, stat: %v", res.IsError, name, statErr)
	}
	return !res.IsError
}

func (s *ruledServer) running() bool {
	s.pool.mu.RLock()
	defer s.pool.mu.RUnlock()
	return len(s.pool.sessions) > 0
}

func TestLocalServerKeepsWriteRules(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	_, err := confine.StartEgressBroker(t.TempDir(), net.Listen)
	testutil.FailErr(t, "start egress broker", err)
	t.Cleanup(func() { _ = confine.StopEgressBroker() })
	s := newRuledServer(t)
	if !s.writes(t, "a.gen.ts") {
		t.Fatal("the server cannot write without a rule")
	}
	s.rules.Store(&confine.WriteRules{Refused: []string{"*.gen.ts"}})
	testutil.WaitFor(t, "the server that could still write ends", func() bool { return !s.running() })
	if s.writes(t, "a.gen.ts") || !s.writes(t, "a.ts") {
		t.Fatal("the restarted server does not hold exactly the ruled files")
	}
	// Nobody is asked about what a server writes, so a rule that asks refuses.
	s.rules.Store(&confine.WriteRules{Asked: "tool: write"})
	if s.writes(t, "a.ts") {
		t.Fatal("the server wrote under a rule that asks")
	}
}

func TestRuledLocalServerNeedsBoundary(t *testing.T) {
	t.Setenv("LYCAON_SANDBOX", "off")
	s := newRuledServer(t)
	if !s.writes(t, "a.ts") {
		t.Fatal("the server cannot write without a rule")
	}
	s.rules.Store(&confine.WriteRules{Refused: []string{"*.gen.ts"}})
	if _, err := s.pool.ensureSession(t.Context(), s.scope, s.entry); err == nil {
		t.Fatal("a server started with nothing to hold it to the rule")
	}
}

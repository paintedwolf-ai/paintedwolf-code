package toolexecution

import (
	"github.com/lycaon/lycaon/internal/tools"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func httpRequestSocketContext(t *testing.T, dir string) tools.ToolContext {
	t.Helper()
	contract, ok := toolcontract.Lookup("http_request")
	if !ok || contract.SocketArg == "" {
		t.Fatalf("http_request contract declares no socket argument: %+v", contract)
	}
	return tools.ToolContext{
		Invocation: tools.Invocation{Contract: contract},
		Identity: tools.InvocationIdentity{SessionID: "task",
			ToolCallID: "call",
			ProjectID:  "project"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}},
			ActiveRootID: "root"},
	}
}

func TestDeclaredSocketArgumentUsesExistingGrantWithoutAsking(t *testing.T) {
	ctx := socketInvocationContext(t)
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "daemon.sock")
	_ = listenUnixSocket(t, sock)
	grant, err := confine.ResolveSocketRequest(sock)
	testutil.FailErr(t, "resolve socket", err)
	grant = retainedTestSocket(t, grant)
	executor := func() *Executor {
		e := NewExecutor(nil, nil, "")
		e.Capabilities.socketRuntime = &memorySocketRuntime{task: []confine.SocketGrant{grant}}
		return e
	}()
	tc := httpRequestSocketContext(t, dir)

	result, err := executor.Capabilities.preflightSocketCapability(ctx, "http_request", map[string]any{"url": "http://localhost/", "unix_socket": sock}, tc)
	testutil.FailErr(t, "preflight granted socket", err)
	if result == nil || len(result.SocketGrants) != 1 || result.SocketGrants[0] != grant {
		t.Fatalf("preflight = %+v, want the granted socket", result)
	}
	tc.Socket.SocketGrants, tc.Socket.SocketCapabilityRuntime = result.SocketGrants, executor.Capabilities.socketRuntime
	claimed, reject := tools.ClaimDeclaredSocket(ctx, tc, sock)
	if reject != nil || claimed.ResolvedPath != grant.ResolvedPath {
		t.Fatalf("claim = %+v %v", claimed, reject)
	}
	if _, reject := tools.ClaimDeclaredSocket(ctx, tc, filepath.Join(dir, "other.sock")); reject == nil {
		t.Fatal("an unreviewed socket was claimable")
	}
}

func TestSocketPreflightWorkerChildFindsRootLease(t *testing.T) {
	ctx := socketInvocationContext(t)
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "daemon.sock")
	_ = listenUnixSocket(t, sock)
	grant, err := confine.ResolveSocketRequest(sock)
	testutil.FailErr(t, "resolve socket", err)
	grant = retainedTestSocket(t, grant)

	rt := &memorySocketRuntime{
		bySession: map[string][]confine.SocketGrant{
			"root-chat-session": {grant},
		},
	}
	executor := func() *Executor { e := NewExecutor(nil, nil, ""); e.Capabilities.socketRuntime = rt; return e }()

	tc := httpRequestSocketContext(t, dir)
	tc.Identity.SessionID = "worker-child-session"
	tc.Identity.RootSessionID = "root-chat-session"

	result, err := executor.Capabilities.preflightSocketCapability(ctx, "http_request", map[string]any{"url": "http://localhost/", "unix_socket": sock}, tc)
	testutil.FailErr(t, "preflight worker child", err)
	if result == nil || len(result.SocketGrants) != 1 || result.SocketGrants[0] != grant {
		t.Fatalf("worker child preflight = %+v, want the root's granted socket", result)
	}

	// Control: an unrelated chat session without a grant must not inherit root-chat-session's lease.
	unrelated := httpRequestSocketContext(t, dir)
	unrelated.Identity.SessionID = "other-child-session"
	unrelated.Identity.RootSessionID = "other-root-session"
	if _, err := executor.Capabilities.preflightSocketCapability(ctx, "http_request", map[string]any{"url": "http://localhost/", "unix_socket": sock}, unrelated); err == nil {
		t.Fatal("unrelated session unexpectedly matched root-chat-session socket lease")
	}
}

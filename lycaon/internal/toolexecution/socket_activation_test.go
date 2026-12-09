package toolexecution

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestSavedSocketAuthorityRequiresInvocationDeclaration(t *testing.T) {
	ctx := socketInvocationContext(t)
	dir := shortTempDir(t)
	paths := []string{filepath.Join(dir, "one.sock"), filepath.Join(dir, "two.sock")}
	for _, path := range paths {
		_ = listenUnixSocket(t, path)
	}
	grants, reject := capabilityrequest.ResolveCapabilitySockets(&capabilityrequest.CapabilityRequest{SocketPaths: paths})
	if reject != nil {
		t.Fatalf("resolve fixture sockets: %v", reject)
	}
	if socketref.Platform().Command == socketref.RetainedObject {
		for i := range grants {
			grants[i] = retainedTestSocket(t, grants[i])
		}
	}
	rt := &memorySocketRuntime{task: grants[:1]}
	executor := func() *Executor {
		e := NewExecutor(nil, nil, "")
		e.Capabilities.socketRuntime = rt
		e.Capabilities.durableSockets = func(string) []confine.SocketGrant { return grants[1:] }
		return e
	}()
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: toolcontract.Contract{Capabilities: toolcontract.CapabilitySocket}},
		Identity: tools.InvocationIdentity{SessionID: "task",
			ToolCallID: "call",
			ProjectID:  "project"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	result, err := executor.Capabilities.preflightSocketCapability(ctx, "command", map[string]any{"command": "pwd"}, tc)
	testutil.FailErr(t, "preflight unrelated command", err)
	if result != nil {
		t.Fatalf("unrelated command inherited sockets: %+v", result)
	}
	for _, path := range paths {
		args := map[string]any{"command": "client", "capability_request": map[string]any{"socket_paths": []any{path}}}
		result, err = executor.Capabilities.preflightSocketCapability(ctx, "command", args, tc)
		testutil.FailErr(t, "reuse declared socket", err)
		if result == nil || len(result.SocketGrants) != 1 || result.SocketGrants[0].ApprovedPath != path {
			t.Fatalf("declaring %s activated the wrong sockets: %+v", path, result)
		}
	}
	if len(rt.task) != 1 {
		t.Fatal("invocation narrowing changed the saved grant")
	}
}

// capabilityAuthorityExecutor registers a stub for each tool that records
// whether dispatch reached it. No checkpoint manager is wired, so any card the
// invocation tries to raise fails the call.
func capabilityAuthorityExecutor(t *testing.T, toolNames ...string) (*Executor, map[string]bool) {
	t.Helper()
	registry := tools.NewDefaultRegistry()
	entered := map[string]bool{}
	for _, name := range toolNames {
		testutil.FailErr(t, "register "+name, registry.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			entered[name] = true
			return "ok", nil
		}))
	}
	return NewExecutor(nil, registry, "implement"), entered
}

func capabilityAuthorityContext(t *testing.T, tool, root string) tools.ToolContext {
	t.Helper()
	return tools.ToolContext{
		Invocation: tools.Invocation{Contract: catalogContract(t, tool)},
		Identity:   tools.InvocationIdentity{SessionID: "task", ToolCallID: "call", ProjectID: "project", Agent: "implement"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}
}

// A socket-only tool refuses a direct-IP capability request against its
// contract before dispatch; a tool that declares direct IP does not.
func TestSocketOnlyToolRefusesDirectIPRequest(t *testing.T) {
	ctx := socketInvocationContext(t)
	dir := shortTempDir(t)
	executor, entered := capabilityAuthorityExecutor(t, "terminal_open", "command")
	args := map[string]any{"command": "client", "capability_request": map[string]any{"direct_ip": true}}

	_, err := executor.Invoke(ctx, "terminal_open", args, capabilityAuthorityContext(t, "terminal_open", dir))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid || reject.Data["capability"] != "direct_ip" {
		t.Fatalf("terminal_open with direct_ip = %v, want %s for direct_ip", err, policycode.SandboxCapabilityRequestInvalid)
	}
	if entered["terminal_open"] {
		t.Fatal("refused terminal_open reached dispatch")
	}

	_, err = executor.Invoke(ctx, "command", args, capabilityAuthorityContext(t, "command", dir))
	if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("command declares direct IP but was refused against its contract: %+v", reject)
	}
}

// With approvals disabled a socket request raises no card, issues the
// current-call permit and records a never_ask decision; an invalid socket path
// is still refused. With approvals enabled the same request needs a card.
func TestNeverAskStandsDownSocketCardButKeepsValidationAndRecord(t *testing.T) {
	ctx := socketInvocationContext(t)
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "daemon.sock")
	_ = listenUnixSocket(t, sock)
	request := func(path string) map[string]any {
		return map[string]any{"command": "client", "capability_request": map[string]any{"socket_paths": []any{path}}}
	}

	asking, askingEntered := capabilityAuthorityExecutor(t, "command")
	asking.Capabilities.SetSocketCapabilityRuntime(&memorySocketRuntime{})
	if _, err := asking.Invoke(ctx, "command", request(sock), capabilityAuthorityContext(t, "command", dir)); err == nil || askingEntered["command"] {
		t.Fatalf("socket request with approvals enabled ran without a card: err=%v", err)
	}

	executor, entered := capabilityAuthorityExecutor(t, "command")
	runtime := &memorySocketRuntime{}
	recorder := &capabilityRecorder{}
	executor.Capabilities.SetSocketCapabilityRuntime(runtime)
	executor.Capabilities.SetApprovalsDisabled(func(string) bool { return true })
	executor.Approvals.SetAuthzRecorder(recorder)

	_, err := executor.Invoke(ctx, "command", request(sock), capabilityAuthorityContext(t, "command", dir))
	testutil.FailErr(t, "never_ask socket invocation", err)
	if !entered["command"] {
		t.Fatal("never_ask socket invocation did not dispatch")
	}
	if len(runtime.permits) != 1 {
		t.Fatalf("never_ask issued %d current-call permits, want 1", len(runtime.permits))
	}
	assertSocketLedgerSource(t, recorder.records, authzledger.ActionCapabilityGranted, authzledger.AuthorizationSourceNeverAsk)

	entered["command"] = false
	_, err = executor.Invoke(ctx, "command", request(filepath.Join(dir, "missing.sock")), capabilityAuthorityContext(t, "command", dir))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.SandboxSocketPathNotFound {
		t.Fatalf("missing socket under never_ask = %v, want %s", err, policycode.SandboxSocketPathNotFound)
	}
	if entered["command"] {
		t.Fatal("invalid socket request reached dispatch under never_ask")
	}
}

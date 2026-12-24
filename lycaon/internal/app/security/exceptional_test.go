package security

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/protection"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
)

type directAuditFixture struct {
	records  []authzledger.DirectIPLifecycleRecord
	canceled bool
}

func (a *directAuditFixture) AppendDirectIPLifecycle(ctx context.Context, record authzledger.DirectIPLifecycleRecord) {
	a.records = append(a.records, record)
	a.canceled = ctx.Err() != nil
}

func TestExceptionalCapabilitiesReleasePermitsAtRunEndAndGrantsAtChatDisposal(t *testing.T) {
	host := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	control := &toolexecution.Capabilities{}
	var runtime Runtime
	audit := &directAuditFixture{}
	var recovered protection.DirectIPReconstructHook
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	previous := tools.ExternalAccessBuilder
	t.Cleanup(func() { tools.SetExternalAccessBuilder(previous) })
	grantStore := settings.NewMemoryCapabilityGrantStore()
	testutil.FailErr(t, "bind exceptional capabilities", runtime.BuildExceptional(ctx, control, nil, grantStore, func(string) bool { return false }, host.Resources, audit, func(h protection.DirectIPReconstructHook) { recovered = h }))
	socket, owner := exceptionalSocketFixture(t)
	t.Cleanup(runtime.Sockets.Close)
	sockTarget := hitl.ApprovalSocketTarget{ApprovedPath: socket.ApprovedPath, ResolvedPath: socket.ResolvedPath, Binding: socket.Binding}
	if created, err := grantStore.ApplyGrant(hitl.ApprovalGrant{
		ID:               "socket-grant",
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    "chat",
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: socket.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{sockTarget}}},
		ApprovedPath:     socket.ApprovedPath,
		ResolvedPath:     socket.ResolvedPath,
		Binding:          socket.Binding,
		OwnerOperationID: "checkpoint",
	}); err != nil || !created {
		t.Fatalf("socket grant was not installed: created=%v err=%v", created, err)
	}
	checkSocketScopes(t, runtime.Sockets, socket)
	owner.Close()
	runtime.Sockets.IssuePermit("chat", hitl.EffectPermitIdentity{SessionID: "chat", ToolCallID: "call"}, "digest", socket)
	lease := hitl.DirectIPLease{ActionDigest: "action", RequestDigest: "request", ConfinementDigest: "roots", ChatConfinementDigest: "chat-roots"}
	if created, err := grantStore.ApplyGrant(hitl.ApprovalGrant{
		ID:               "ip-grant",
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    "chat",
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: lease.ChatConfinementDigest, DirectIP: &hitl.DirectIPSubject{Lease: lease}},
		OwnerOperationID: "checkpoint",
	}); err != nil || !created {
		t.Fatalf("direct-IP grant was not installed: created=%v err=%v", created, err)
	}
	runtime.DirectIP.IssuePermit(hitl.EffectPermitIdentity{SessionID: "chat", ToolCallID: "call"}, "action", "request", "roots")
	testutil.FailErr(t, "release run resources", host.Resources.Registry.Release(t.Context(), resourcelifecycle.SessionScope("chat")))
	if ok, _ := runtime.Sockets.ConsumePermit(hitl.EffectPermitIdentity{SessionID: "chat", ToolCallID: "call"}, "digest", socket); ok {
		t.Fatal("run cleanup retained socket permit")
	}
	if runtime.DirectIP.Authorized(hitl.EffectPermitIdentity{SessionID: "chat", ToolCallID: "call"}, "action") {
		t.Fatal("run cleanup retained direct-IP permit")
	}
	if len(grantStore.ListGrants("chat")) != 2 {
		t.Fatal("run cleanup revoked reusable chat grants")
	}
	testutil.FailErr(t, "dispose the chat", host.Resources.Registry.Dispose(t.Context(), resourcelifecycle.SessionScope("chat")))
	if lease, err := socket.Binding.Acquire(); !errors.Is(err, socketref.ErrUnbound) {
		if lease != nil {
			lease.Close()
		}
		t.Fatalf("chat disposal retained socket reference: %v", err)
	}
	if len(grantStore.ListGrants("chat")) != 0 {
		t.Fatal("chat disposal retained exceptional grants")
	}
	recovered("chat", "worker", "ignored")
	if len(audit.records) != 1 || audit.records[0].SessionID != "chat" || !audit.records[0].Background || len(audit.records[0].DeclaredDestinations) != 0 || audit.canceled {
		t.Fatalf("recovery audit lost facts or inherited cancellation: %+v canceled=%v", audit.records, audit.canceled)
	}
}

func checkSocketScopes(t *testing.T, runtime tools.SocketCapabilityRuntime, chat confine.SocketGrant) {
	t.Helper()
	other, err := socketref.Capture(chat.ApprovedPath)
	testutil.FailErr(t, "capture distinct binding", err)
	defer other.Close()
	once := chat
	once.Binding = other.Binding()
	for _, c := range []struct {
		grant, durable confine.SocketGrant
		want           string
	}{
		{chat, chat, "project"},
		{chat, once, "chat"},
		{once, chat, "current_action"},
	} {
		out := &tools.ToolInvocationOut{}
		tc := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "chat"},
			Socket:   tools.InvocationSocket{SocketCapabilityRuntime: runtime, DurableSocketGrants: []confine.SocketGrant{c.durable}, SocketGrants: []confine.SocketGrant{c.grant}},
			Effects:  tools.InvocationEffects{Out: out},
			Direct:   tools.InvocationDirect{DirectIPDeclared: []string{"203.0.113.10:443"}},
		}
		tools.CaptureExternalAccess(tc, []confine.EgressHost{{Host: "203.0.113.10", Port: 443, Transport: "tcp", Allowed: true, Attempts: 1}}, true)
		access := out.ExternalAccess
		if access == nil || access.Direct == nil || len(access.Endpoints) != 1 || len(access.Sockets) != 1 || access.Sockets[0].Scope != c.want {
			t.Fatalf("external access %+v, want socket scope %q", access, c.want)
		}
	}
}

func exceptionalSocketFixture(t *testing.T) (confine.SocketGrant, *socketref.Lease) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "ex-") //nolint:usetesting // Kernel Unix socket paths are bounded.
	testutil.FailErr(t, "exceptional socket directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(root, "state"))
	path := filepath.Join(root, "service")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "exceptional listener", err)
	t.Cleanup(func() { _ = listener.Close() })
	grant, err := confine.ResolveSocketRequest(path)
	testutil.FailErr(t, "exceptional socket label", err)
	owner, err := socketref.Capture(path)
	testutil.FailErr(t, "exceptional socket reference", err)
	t.Cleanup(owner.Close)
	grant.Binding = owner.Binding()
	return grant, owner
}

type failingExceptionalLifetime struct{ err error }

func (l failingExceptionalLifetime) RegisterCleanup(string, int, func(context.Context, string) error) error {
	return l.err
}
func (l failingExceptionalLifetime) RegisterDisposal(string, int, func(context.Context, string) error) error {
	return l.err
}

func TestExceptionalSocketRuntimeClosesOnPartialWiringFailure(t *testing.T) {
	failure := errors.New("session resources unavailable")
	var runtime Runtime
	grantStore := settings.NewMemoryCapabilityGrantStore()
	err := runtime.BuildExceptional(t.Context(), &toolexecution.Capabilities{}, nil, grantStore, nil, failingExceptionalLifetime{err: failure}, nil, nil)
	if !errors.Is(err, failure) {
		t.Fatalf("wiring failure=%v", err)
	}
	grant, _ := exceptionalSocketFixture(t)
	target := hitl.ApprovalSocketTarget{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding}
	if created, _ := grantStore.ApplyGrant(hitl.ApprovalGrant{
		ID:               "grant",
		Scope:            hitl.ApprovalGrantScopeChat,
		ChatSessionID:    "chat",
		Predicate:        hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: grant.ApprovedPath, Socket: &hitl.SocketSubject{Targets: []hitl.ApprovalSocketTarget{target}}},
		ApprovedPath:     grant.ApprovedPath,
		ResolvedPath:     grant.ResolvedPath,
		Binding:          grant.Binding,
		OwnerOperationID: "checkpoint",
	}); created {
		t.Fatal("failed wiring left socket authority open")
	}
}

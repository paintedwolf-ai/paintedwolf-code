package toolexecution_test

import (
	"context"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// An http_request unix_socket is daemon authority: with no grant, the call
// raises the exact socket card before the handler runs.
func TestHTTPRequestUnixSocketAsksForExactSocketAuthority(t *testing.T) {
	setSocketReferenceState(t)
	dir, err := os.MkdirTemp("/tmp", "lyc-ask-") //nolint:usetesting // Socket paths must stay short.
	testutil.FailErr(t, "mkdir socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", sock)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = listener.Close() })
	grant, err := confine.ResolveSocketRequest(sock)
	testutil.FailErr(t, "resolve socket", err)

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	profiles := fixtureToolProfiles(t)
	for i := range profiles {
		if profiles[i].ID == "implement" {
			profiles[i].Tools["http_request"] = true
		}
	}
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), profiles)
	registry := tools.NewDefaultRegistry()
	entered := make(chan struct{}, 1)
	testutil.FailErr(t, "register http_request", registry.Register("http_request", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		entered <- struct{}{}
		return "{}", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "implement")
	manager := &asyncHITL{requested: make(chan struct{}, 4)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, gate)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}},
			ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "task",
			ToolCallID: "call",
			Agent:      "implement"},
	}
	done := make(chan error, 1)
	go func() {
		_, err := executor.Invoke(ctx, "http_request", map[string]any{"url": "http://docker.invalid/info", "unix_socket": "daemon.sock"}, tc)
		done <- err
	}()

	select {
	case <-manager.requested:
	case err := <-done:
		t.Fatalf("returned without asking: %v", err)
	case <-ctx.Done():
		t.Fatal("no socket card raised")
	}
	select {
	case <-entered:
		t.Fatal("handler ran before the socket was approved")
	default:
	}
	card := hitl.PayloadAs[*hitl.SocketCapability](manager.request.Payload)
	if card == nil || len(card.Targets) != 1 || card.Targets[0].ResolvedPath != grant.ResolvedPath {
		t.Fatalf("socket card = %+v, want %s", card, grant.ResolvedPath)
	}
	if manager.request.Explanation == nil || manager.request.Explanation.Who != hitl.WhoAgentAction {
		t.Fatalf("explanation = %+v, want the host-dialed socket copy", manager.request.Explanation)
	}
	cancel()
	<-done
}

// A same-chat command using an own-socket reference needs no socket capability
// request, completes through the command handler, and raises zero checkpoints,
// while another chat running the same client operation must declare
// capability_request.socket_paths and receives the production socket approval
// plan card before execution.
func TestOwnSocketCommandUsesZeroCardsWhileOtherChatSocketRequestsReviewCard(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	setSocketReferenceState(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	stageApprovals(t, settings.ApprovalEffectAsk)
	dir, err := os.MkdirTemp("/tmp", "lyc-own-") //nolint:usetesting // Socket paths must stay short.
	testutil.FailErr(t, "mkdir socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "srv.sock")
	listener, err := net.Listen("unix", sock)
	testutil.FailErr(t, "listen unix", err)
	t.Cleanup(func() { _ = listener.Close() })
	grant, err := confine.ResolveSocketRequest(sock)
	testutil.FailErr(t, "resolve socket", err)
	ref, _ := confine.SocketEndpointReferences(grant.ResolvedPath)
	clientCmd := "client " + ref

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	profiles := fixtureToolProfiles(t)
	for i := range profiles {
		if profiles[i].ID == "implement" {
			profiles[i].Tools["http_request"] = true
		}
	}
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), profiles)
	registry := tools.NewDefaultRegistry()
	type handlerEntry struct {
		sessionID string
		command   string
	}
	entered := make(chan handlerEntry, 4)
	testutil.FailErr(t, "register command", registry.Register("command", func(_ context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		cmd, _ := args["command"].(string)
		entered <- handlerEntry{sessionID: tc.Identity.SessionID, command: cmd}
		return "ok", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "implement")
	manager := &asyncHITL{requested: make(chan struct{}, 4)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, gate)

	// 1. Same chat using an own-socket reference: completes through the handler with zero checkpoints.
	ctx1, cancel1 := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel1()
	sameChatTC := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "chat-a", ToolCallID: "call-a", ProjectID: "proj-1", Agent: "implement"},
	}
	type invokeResult struct {
		out string
		err error
	}
	done1 := make(chan invokeResult, 1)
	go func() {
		out, invokeErr := executor.Invoke(ctx1, "command", map[string]any{"command": clientCmd}, sameChatTC)
		done1 <- invokeResult{out: out, err: invokeErr}
	}()
	select {
	case <-manager.requested:
		cancel1()
		<-done1
		t.Fatalf("same-chat own-socket command unexpectedly raised checkpoint: %+v", manager.request)
	case res := <-done1:
		testutil.FailErr(t, "same-chat command with own-socket reference", res.err)
		if res.out != "ok" {
			t.Fatalf("same-chat output = %q, want ok", res.out)
		}
	case <-ctx1.Done():
		t.Fatal("same-chat command timed out")
	}
	select {
	case entry := <-entered:
		if entry.sessionID != "chat-a" || entry.command != clientCmd {
			t.Fatalf("same-chat handler entry = %+v, want session chat-a command %q", entry, clientCmd)
		}
	default:
		t.Fatal("same-chat command did not enter handler")
	}
	if len(manager.requested) != 0 {
		t.Fatalf("same-chat command raised %d unexpected checkpoints", len(manager.requested))
	}

	// 2. Another chat running the same client operation: raises the production socket review card.
	ctx2, cancel2 := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel2()
	otherChatTC := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "chat-b", ToolCallID: "call-b", ProjectID: "proj-1", Agent: "implement"},
	}
	done2 := make(chan error, 1)
	go func() {
		_, invokeErr := executor.Invoke(ctx2, "command", map[string]any{
			"command":            clientCmd,
			"capability_request": map[string]any{"socket_paths": []any{sock}},
		}, otherChatTC)
		done2 <- invokeErr
	}()

	select {
	case <-manager.requested:
	case invokeErr := <-done2:
		t.Fatalf("other-chat socket command returned without raising review card: %v", invokeErr)
	case <-ctx2.Done():
		t.Fatal("other-chat socket command raised no review card")
	}
	select {
	case entry := <-entered:
		t.Fatalf("other-chat command entered handler %+v before socket review", entry)
	default:
	}
	if hitl.PayloadAs[*hitl.SocketCapability](manager.request.Payload) == nil || len(hitl.PayloadAs[*hitl.SocketCapability](manager.request.Payload).Targets) != 1 || hitl.PayloadAs[*hitl.SocketCapability](manager.request.Payload).Targets[0].ResolvedPath != grant.ResolvedPath {
		t.Fatalf("other-chat socket card = %+v, want %s", hitl.PayloadAs[*hitl.SocketCapability](manager.request.Payload), grant.ResolvedPath)
	}
	if manager.request.ApprovalPlan == nil {
		t.Fatal("other-chat socket review card has nil ApprovalPlan")
	}
	cancel2()
	<-done2
}

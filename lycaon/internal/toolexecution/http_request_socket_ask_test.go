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
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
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
	card := manager.request.SocketCapability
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
// request and raises zero approval cards, while another chat reaching the same
// socket must declare capability_request.socket_paths and receives the
// production socket approval plan card before execution.
func TestOwnSocketCommandUsesZeroCardsWhileOtherChatSocketRequestsReviewCard(t *testing.T) {
	setSocketReferenceState(t)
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

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	registry := tools.NewDefaultRegistry()
	entered := make(chan string, 4)
	testutil.FailErr(t, "register command", registry.Register("command", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		entered <- tc.Identity.SessionID
		return "{}", nil
	}))
	executor := toolexecution.NewExecutor(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate), registry, "implement")
	manager := &asyncHITL{requested: make(chan struct{}, 4)}
	executor.Approvals.SetCheckpointManager(t.Context(), manager, gate)

	// 1. Same chat using an own-socket reference: no capability_request.socket_paths, zero approval cards.
	ctx1, cancel1 := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel1()
	sameChatTC := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "chat-a", ToolCallID: "call-a", ProjectID: "proj-1", Agent: "implement"},
	}
	done1 := make(chan error, 1)
	go func() {
		_, invokeErr := executor.Invoke(ctx1, "command", map[string]any{"command": "echo " + ref}, sameChatTC)
		done1 <- invokeErr
	}()
	select {
	case <-manager.requested:
		cancel1()
		<-done1
		if manager.request.SocketCapability != nil {
			t.Fatalf("same-chat own-socket command unexpectedly raised a socket approval card: %+v", manager.request.SocketCapability)
		}
		if manager.request.ApprovalPlan != nil {
			for _, target := range manager.request.ApprovalPlan.Subject.Targets {
				if target.Kind == "socket_path" {
					t.Fatalf("same-chat own-socket command unexpectedly included a socket review target: %+v", target)
				}
			}
		}
	case invokeErr := <-done1:
		testutil.FailErr(t, "same-chat command with own-socket reference", invokeErr)
		select {
		case sid := <-entered:
			if sid != "chat-a" {
				t.Fatalf("entered session = %q, want chat-a", sid)
			}
		default:
			t.Fatal("same-chat command did not enter handler")
		}
	case <-ctx1.Done():
		t.Fatal("same-chat command timed out")
	}

	// 2. Another chat requesting the same socket: raises the production socket review approval plan card.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	otherChatTC := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "chat-b", ToolCallID: "call-b", ProjectID: "proj-1", Agent: "implement"},
	}
	done := make(chan error, 1)
	go func() {
		_, invokeErr := executor.Invoke(ctx, "command", map[string]any{
			"command":            "client " + ref,
			"capability_request": map[string]any{"socket_paths": []any{sock}},
		}, otherChatTC)
		done <- invokeErr
	}()

	select {
	case <-manager.requested:
	case invokeErr := <-done:
		t.Fatalf("other-chat socket command returned without raising review card: %v", invokeErr)
	case <-ctx.Done():
		t.Fatal("other-chat socket command raised no review card")
	}
	select {
	case sid := <-entered:
		t.Fatalf("other-chat command entered handler %q before socket review", sid)
	default:
	}
	if manager.request.SocketCapability == nil || len(manager.request.SocketCapability.Targets) != 1 || manager.request.SocketCapability.Targets[0].ResolvedPath != grant.ResolvedPath {
		t.Fatalf("other-chat socket card = %+v, want %s", manager.request.SocketCapability, grant.ResolvedPath)
	}
	if manager.request.ApprovalPlan == nil {
		t.Fatal("other-chat socket review card has nil ApprovalPlan")
	}
	cancel()
	<-done
}

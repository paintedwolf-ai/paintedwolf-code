//go:build unix

package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func captureApprovedSocket(ctx context.Context, path string) (confine.SocketGrant, error) {
	grant, err := confine.ResolveSocketRequest(path)
	if err != nil {
		return confine.SocketGrant{}, err
	}
	return confine.CaptureSocketGrant(ctx, grant)
}

// A stage that changes a file inherits the sockets of its call. The review of
// the change asks for what the file needs and never again for a socket the
// person already approved.
func TestFileChangeReviewKeepsTheCallsSocketApprovals(t *testing.T) {
	admissiontest.Enable(t)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	const approved, second = "approved", "second"
	notes := func(root string) tools.FileChange { return tools.FileChange{Path: filepath.Join(root, "notes.txt")} }
	for name, tc := range map[string]struct {
		sockets []string
		chat    string
		expires *time.Time
		change  func(root string) tools.FileChange
		// socketCard says the socket itself is asked about before the change.
		socketCard bool
		gates      []api.ApprovalGate
	}{
		"approved socket":           {sockets: []string{approved}, chat: "chat", change: notes},
		"approved until later":      {sockets: []string{approved}, chat: "chat", expires: &future, change: notes},
		"approval has ended":        {sockets: []string{approved}, chat: "chat", expires: &past, change: notes, socketCard: true},
		"approved in another chat":  {sockets: []string{approved}, chat: "other", change: notes, socketCard: true},
		"second socket not covered": {sockets: []string{approved, second}, chat: "chat", change: notes, socketCard: true},
		"policy file": {sockets: []string{approved}, chat: "chat", gates: []api.ApprovalGate{api.GateAgentPolicyChange}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "AGENTS.md")}
		}},
		"outside the folders": {sockets: []string{approved}, chat: "chat", gates: []api.ApprovalGate{api.GateOutsideRootsWrite}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(filepath.Dir(root), "elsewhere", "notes.txt")}
		}},
		"no recovery copy": {sockets: []string{approved}, chat: "chat", gates: []api.ApprovalGate{api.GateExplicitApprovalRequest}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt"), RecoveryLoss: true}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := socketInvocationContext(t)
			root := shortTempDir(t)
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "open the approval store", err)
			t.Cleanup(store.Close)
			registry, err := tools.NewCatalogRegistry(approvalCatalog(t))
			testutil.FailErr(t, "registry", err)
			grants := settings.NewMemoryCapabilityGrantStore()
			runtime := approvalstate.NewSocketCapabilityRuntime(grants)
			t.Cleanup(runtime.Close)
			e := NewExecutor(nil, registry, "implement")
			e.Capabilities.SetSocketCapabilityRuntime(runtime)
			cards := &invariantCheckpointMgr{status: api.CheckpointStatusRejected}
			e.Approvals.checkpointMgr, e.Approvals.approvalGate = cards, settings.NewRuleApprovalGate(store, settingstest.EmptySources())

			var paths []any
			for _, socket := range tc.sockets {
				path := filepath.Join(root, socket)
				listenUnixSocket(t, path)
				paths = append(paths, path)
			}
			grant, err := captureApprovedSocket(ctx, paths[0].(string))
			testutil.FailErr(t, "capture the approved socket", err)
			_, err = grants.ApplyGrant(hitl.ApprovalGrant{
				ID: "socket", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: tc.chat, ExpiresAt: tc.expires,
				ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding, OwnerOperationID: "answer",
				Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: grant.ApprovedPath, Socket: &hitl.SocketSubject{
					Targets: []hitl.ApprovalSocketTarget{{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding}},
				}},
			})
			testutil.FailErr(t, "save the answer", err)
			var requested, covered []string
			for _, path := range paths {
				requested = append(requested, path.(string))
			}
			if ended := tc.expires != nil && tc.expires.Before(time.Now()); !ended && tc.chat == "chat" {
				covered = requested[:1]
			}
			if got := e.Capabilities.ApprovedSockets("chat", "project", requested); !slices.Equal(got, covered) {
				t.Fatalf("the saved approval covers %v, want %v", got, covered)
			}

			call := tools.ToolContext{
				Invocation: tools.Invocation{Contract: contract},
				Identity:   tools.InvocationIdentity{ProjectID: "project", SessionID: "chat", ToolCallID: "call"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			}
			args := map[string]any{"command": "true", "capability_request": map[string]any{"socket_paths": paths}}
			preflight, err := e.Capabilities.preflightSocketCapability(ctx, "command", args, call)
			if tc.socketCard {
				if err == nil || cards.req.ProposedAction == nil || len(cards.req.ProposedAction.Sockets.SocketGrants) != len(paths) {
					t.Fatalf("the socket was not asked about: %v, %+v", err, cards.req)
				}
				return
			}
			testutil.FailErr(t, "use the approved socket", err)
			e.applySocketPreflight(&call, preflight)
			change := tc.change(root)
			stage := freshProgramOwnerContext("command", contract, "stage", "project", "chat", call)
			err = e.Boundary.fileChangeReviewer("command", map[string]any{"command": "true"}, stage)(ctx, []tools.FileChange{change})
			if len(tc.gates) == 0 {
				testutil.FailErr(t, "change a project file", err)
				if cards.req.Decision != nil {
					t.Fatalf("asked again: %v", cards.req.Decision.Gates())
				}
				return
			}
			if err == nil || cards.req.Decision == nil || !slices.Equal(cards.req.Decision.Gates(), tc.gates) {
				t.Fatalf("asked for %+v (%v), want %v", cards.req.Decision, err, tc.gates)
			}
		})
	}

	// A socket the call holds without an answer still asks at the change.
	t.Run("unanswered socket", func(t *testing.T) {
		ctx := socketInvocationContext(t)
		root := shortTempDir(t)
		path := filepath.Join(root, "service")
		listenUnixSocket(t, path)
		grant, err := captureApprovedSocket(ctx, path)
		testutil.FailErr(t, "capture the socket", err)
		registry, err := tools.NewCatalogRegistry(approvalCatalog(t))
		testutil.FailErr(t, "registry", err)
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "open the approval store", err)
		t.Cleanup(store.Close)
		e := NewExecutor(nil, registry, "implement")
		cards := &invariantCheckpointMgr{status: api.CheckpointStatusRejected}
		e.Approvals.checkpointMgr, e.Approvals.approvalGate = cards, settings.NewRuleApprovalGate(store, settingstest.EmptySources())
		call := tools.ToolContext{
			Invocation: tools.Invocation{Contract: contract},
			Identity:   tools.InvocationIdentity{ProjectID: "project", SessionID: "chat", ToolCallID: "call"},
			Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			Socket:     tools.InvocationSocket{SocketGrants: []confine.SocketGrant{grant}},
		}
		if err := e.Boundary.fileChangeReviewer("command", map[string]any{"command": "true"}, call)(ctx, []tools.FileChange{notes(root)}); err == nil {
			t.Fatal("an unanswered socket went through")
		}
		if cards.req.Decision == nil || !slices.Equal(cards.req.Decision.Gates(), []api.ApprovalGate{api.GateUnobservedChannel}) {
			t.Fatalf("nobody was asked about the socket: %+v", cards.req)
		}
	})
}

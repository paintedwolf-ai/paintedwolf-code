package toolexecution

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecutionReviewPreservesPackageAndPolicyFacts(t *testing.T) {
	root := t.TempDir()
	execution := &packageexec.Execution{Manager: "npm"}
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
			ActiveRootID: "root"},
		Execution: tools.InvocationExecution{ProcessControl: true},
		Files: tools.InvocationFiles{PackageExecution: execution,
			PolicyWriteGrants: []confine.ProtectedPathGrant{confine.NewProtectedPathGrant(filepath.Join(root, "AGENTS.md"))}},
	}
	executor := NewExecutor(nil, nil, "implement")
	action := executor.Process.executionCapabilityAction(t.Context(), "command", map[string]any{"command": "example"}, tc)
	if action.Execution.PackageExecution != execution || len(action.Mutations.AgentPolicy) != 1 {
		t.Fatalf("execution capability dropped independent review facts: %+v", action)
	}
}

func TestMergeHostResourceConnectionsBounds(t *testing.T) {
	t.Parallel()

	// Negative: unsupported transport returns CodeCapabilityRequestInvalid and does not mutate caller args.
	origArgs := map[string]any{
		"command": "curl",
		"capability_request": map[string]any{
			"socket_paths": []string{"/run/existing.sock"},
		},
	}
	merged, reject := mergeHostResourceConnections(origArgs, hostresources.ConnectionRequest{
		LocalServices: []hostresources.LocalServiceEndpoint{{Transport: "tcp_invalid", Target: "127.0.0.1:9999"}},
	})
	if merged != nil || reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
		t.Fatalf("unsupported transport = (%v, %+v), want nil + %s", merged, reject, policycode.SandboxCapabilityRequestInvalid)
	}

	// Positive control: unix sockets and direct destinations merge, sort, and do not mutate origArgs.
	merged, reject = mergeHostResourceConnections(origArgs, hostresources.ConnectionRequest{
		LocalServices:      []hostresources.LocalServiceEndpoint{{Transport: hostresources.LocalServiceUnixSocket, Target: "/run/alpha.sock"}},
		DirectDestinations: []string{"10.0.0.2:443", "10.0.0.1:443"},
	})
	if reject != nil || merged == nil {
		t.Fatalf("valid merge failed: merged=%v reject=%+v", merged, reject)
	}
	capReq := merged["capability_request"].(map[string]any)
	wantSockets := []string{"/run/alpha.sock", "/run/existing.sock"}
	if !reflect.DeepEqual(capReq["socket_paths"], wantSockets) {
		t.Fatalf("socket_paths = %v, want %v", capReq["socket_paths"], wantSockets)
	}
	direct := capReq["direct_ip"].(map[string]any)
	wantDirect := []string{"10.0.0.1:443", "10.0.0.2:443"}
	if !reflect.DeepEqual(direct["declared_destinations"], wantDirect) {
		t.Fatalf("declared_destinations = %v, want %v", direct["declared_destinations"], wantDirect)
	}
	// Caller's nested map must remain unmodified.
	origCap := origArgs["capability_request"].(map[string]any)
	if _, leaked := origCap["direct_ip"]; leaked {
		t.Fatal("mergeHostResourceConnections mutated caller's capability_request map")
	}
}

func TestInvokeNativeArgumentMergeAndDisclosureBounds(t *testing.T) {
	t.Parallel()

	parent, tc := frameFixture(t)
	classes, _ := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{ID: "fixture", CommandEffects: classes}})
	executor := NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), tools.NewDefaultRegistry(), "fixture")
	definition := nativeDefinition(t, "read")
	surface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{ProfileID: "fixture"}, []toolcontract.OperationDefinition{definition})
	testutil.FailErr(t, "freeze surface", err)
	frame, err := FreezeProgramFrame(t.Context(), parent, tc, ProgramModelInvocation{ToolName: "command", Arguments: map[string]any{"command": "fixture"}}, stageMemory(t, 64<<20))
	testutil.FailErr(t, "freeze frame", err)
	t.Cleanup(frame.Close)

	child := parent
	child.Identity.ExecutionID = "child-bounds"
	child.Identity.ParentExecutionID = "parent"
	bound, err := toolcontract.BindOperation(definition, child, "cat", definition.Facts().Commands[0].Effects[0].Mode, nil)
	testutil.FailErr(t, "bind native read", err)

	owner := progresstest.New(t, parent.SessionID)
	progresstest.SeedRows(t, owner, parent.SessionID, progress.RowSpec{Label: "Inspect"})

	// Negative: disclosure that changes operation attribution (InvokeOwner != nil alongside DisclosedArgv) is refused.
	var out bytes.Buffer
	disclosedArgv := &commandprogram.ArgvReview{OperationID: "read", Command: "cat", Operands: []string{"b.txt"}}
	badEffect := NativeEffect{
		Operation: bound,
		Stage:     toolcontract.ExecutionStage{ExecutionID: "child-bounds", OperationID: "read", Argv: []string{"cat", "a.txt"}},
		Arguments: map[string]any{"path": "a.txt"},
		Argv:      &commandprogram.ArgvReview{OperationID: "read", Command: "cat", Operands: []string{"a.txt"}},
		Streams:   commandprogram.Streams{Output: &out},
		PrepareReviewed: func(ctx context.Context, resolved map[string]any, actual tools.ToolContext) (PreparedNativeEffect, error) {
			return PreparedNativeEffect{
				Operation:     bound,
				DisclosedArgv: disclosedArgv,
				InvokeOwner: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true}, nil
				},
			}, nil
		},
	}
	observer := nativeStartFunc(func(context.Context, toolcontract.BoundOperation, string, toolcontract.ReviewedOperationInputs) error {
		return nil
	})
	if _, err := executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, observer, badEffect, tc); err == nil {
		t.Fatal("expected InvokeNative to reject disclosure with mismatched InvokeOwner attribution")
	}

	// Positive control: merged Arguments + Argv invoke cleanly and produce expected output.
	goodEffect := NativeEffect{
		Operation: bound,
		Stage:     toolcontract.ExecutionStage{ExecutionID: "child-bounds", OperationID: "read", Argv: []string{"cat", "a.txt"}},
		Arguments: map[string]any{"path": "a.txt"},
		Argv:      &commandprogram.ArgvReview{OperationID: "read", Command: "cat", Operands: []string{"a.txt"}},
		Streams:   commandprogram.Streams{Output: &out},
		PrepareReviewed: func(ctx context.Context, resolved map[string]any, actual tools.ToolContext) (PreparedNativeEffect, error) {
			if resolved["path"] != "a.txt" {
				t.Fatalf("merged args = %v, want path=a.txt", resolved)
			}
			return PreparedNativeEffect{
				Operation: bound,
				InvokeOwner: func(ctx context.Context, actual tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					_, _ = streams.Output.Write([]byte("ok"))
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
				},
			}, nil
		},
	}
	res, err := executor.InvokeNative(t.Context(), frame, surface, stageMemory(t, 64<<20), nativeProgressFixture{owner}, observer, goodEffect, tc)
	testutil.FailErr(t, "InvokeNative valid merged args", err)
	if !res.OwnerInvoked || out.String() != "ok" {
		t.Fatalf("InvokeNative result=%+v out=%q", res, out.String())
	}
}

// The review of a file change accepts the one-time answer about running
// outside the sandbox, and asks for whatever else the change needs.
func TestFileChangeReviewKeepsTheOneTimeExecutionAnswer(t *testing.T) {
	admissiontest.Enable(t)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	for name, tc := range map[string]struct {
		change func(root string) tools.FileChange
		// unanswered leaves the call's request without an answer.
		unanswered bool
		gates      []api.ApprovalGate
	}{
		"project file": {change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt")}
		}},
		"policy file": {gates: []api.ApprovalGate{api.GateAgentPolicyChange}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "AGENTS.md")}
		}},
		"outside the folders": {gates: []api.ApprovalGate{api.GateOutsideRootsWrite}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(filepath.Dir(root), "elsewhere", "notes.txt")}
		}},
		"no recovery copy": {gates: []api.ApprovalGate{api.GateExplicitApprovalRequest}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt"), RecoveryLoss: true}
		}},
		"no answer": {unanswered: true, gates: []api.ApprovalGate{api.GateUnobservedChannel}, change: func(root string) tools.FileChange {
			return tools.FileChange{Path: filepath.Join(root, "notes.txt")}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "project")
			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "open the approval store", err)
			t.Cleanup(store.Close)
			registry, err := tools.NewCatalogRegistry(approvalCatalog(t))
			testutil.FailErr(t, "registry", err)
			e := NewExecutor(nil, registry, "implement")
			answer := &invariantCheckpointMgr{status: api.CheckpointStatusApproved, result: &hitl.DecisionResult{Approved: true}}
			e.Approvals.checkpointMgr, e.Approvals.approvalGate = answer, settings.NewRuleApprovalGate(store, settingstest.EmptySources())
			call := tools.ToolContext{
				Invocation: tools.Invocation{Contract: contract},
				Identity:   tools.InvocationIdentity{ProjectID: "project", SessionID: "chat", ToolCallID: "call"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
			}
			if tc.unanswered {
				call.Execution.HostExecution = true
			} else {
				args := map[string]any{"command": "true", "capability_request": map[string]any{"host_execution": true}}
				testutil.FailErr(t, "allow the command once", e.Process.preflightExecutionCapability(t.Context(), "command", args, &call))
				if answer.req.Decision == nil {
					t.Fatal("nobody was asked about the command")
				}
			}
			cards := &invariantCheckpointMgr{status: api.CheckpointStatusRejected}
			e.Approvals.checkpointMgr = cards
			stage := freshProgramOwnerContext("command", contract, "stage", "project", "chat", call)
			if tc.unanswered {
				stage.Execution.HostExecution = true
			}
			review, _ := e.Boundary.fileChangeReviews("command", map[string]any{"command": "true"}, stage)
			err = review(t.Context(), []tools.FileChange{tc.change(root)})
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
}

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
			applySocketPreflight(e.Capabilities, &call, preflight)
			change := tc.change(root)
			stage := freshProgramOwnerContext("command", contract, "stage", "project", "chat", call)
			review, _ := e.Boundary.fileChangeReviews("command", map[string]any{"command": "true"}, stage)
			err = review(ctx, []tools.FileChange{change})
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
		review, _ := e.Boundary.fileChangeReviews("command", map[string]any{"command": "true"}, call)
		if err := review(ctx, []tools.FileChange{notes(root)}); err == nil {
			t.Fatal("an unanswered socket went through")
		}
		if cards.req.Decision == nil || !slices.Equal(cards.req.Decision.Gates(), []api.ApprovalGate{api.GateUnobservedChannel}) {
			t.Fatalf("nobody was asked about the socket: %+v", cards.req)
		}
	})
}

package toolexecution

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/policycode"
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

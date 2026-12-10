package contract

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type batch6StubApprovalGate struct {
	hitl.ApprovalGate
	result *hitl.ApprovalResult
}

func (g batch6StubApprovalGate) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	return g.result, nil
}

func (g batch6StubApprovalGate) GrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) []hitl.ApprovalGrantOffer {
	return nil
}

func (g batch6StubApprovalGate) AbsorbedGrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) []hitl.ApprovalGrantOffer {
	return nil
}

func (g batch6StubApprovalGate) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, false
}

type batch6StubCheckpointManager struct {
	hitl.CheckpointManager
	final *hitl.CheckpointResponse
}

func (m batch6StubCheckpointManager) RequestCheckpoint(context.Context, hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "batch6-cp-1",
		Status:       hitl.DecisionStatusPending,
	}, nil
}

func (m batch6StubCheckpointManager) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return m.final, nil
}

func (m batch6StubCheckpointManager) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m batch6StubCheckpointManager) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}

func newBatch6Executor(t *testing.T, handler tools.ToolHandler) *toolexecution.Executor {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	if handler == nil {
		handler = func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			t.Fatal("unexpected tool dispatch: expected pre-invoke refusal")
			return "", nil
		}
	}
	if err := reg.Register("command", handler); err != nil {
		t.Fatalf("register command: %v", err)
	}
	return toolexecution.NewExecutor(nil, reg, "implement")
}

func collectBatch6AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses []rejectinventory.Witness
	recordReject := func(name string, err error, wantCode, decision string, sources ...rejectinventory.Source) {
		t.Helper()
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject == nil {
			t.Fatalf("%s: expected *toolrejection.ToolReject, got %v", name, err)
		}
		if reject.Code != wantCode {
			t.Fatalf("%s: reject code = %q, want %q", name, reject.Code, wantCode)
		}
		witnesses = append(witnesses, rejectinventory.Witness{
			Code:     reject.Code,
			Decision: decision,
			Sources:  sources,
		})
	}

	ctx := t.Context()
	projectRoot := t.TempDir()
	cmdContract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command tool contract missing")
	}
	baseTC := tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "batch6-chat", ToolCallID: "call-batch6"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectRoot, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}

	// 1. internal/toolexecution/host_resources.go:52 — hostResourceSource == nil.
	execNoHostRes := newBatch6Executor(t, nil)
	_, err := execNoHostRes.Invoke(ctx, "command", map[string]any{
		"command":            "echo hostres",
		"capability_request": map[string]any{"host_resources": []any{"db"}},
	}, baseTC)
	recordReject(
		"host_resources without catalog source",
		err,
		isolation.CodeCapabilityRequestInvalid,
		"field github.com/lycaon/lycaon/internal/toolexecution.Network.hostResourceSource",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Network)(nil), "expandHostResourceConnections"), Target: rejectCarrier, Branch: "if =="},
	)

	// 2. internal/toolexecution/host_resources.go:67 — unmet host resources.
	execUnmetHostRes := newBatch6Executor(t, nil)
	execUnmetHostRes.Network.SetHostResourceConnectionSource(func(
		context.Context,
		[]string,
		hostresources.ProjectContext,
		[]hostresources.ExecutionSurface,
	) (hostresources.ActionResolution, []string) {
		return hostresources.ActionResolution{}, []string{"missing-db"}
	})
	_, err = execUnmetHostRes.Invoke(ctx, "command", map[string]any{
		"command":            "echo hostres",
		"capability_request": map[string]any{"host_resources": []any{"missing-db"}},
	}, baseTC)
	recordReject(
		"host_resources unmet",
		err,
		isolation.CodeCapabilityRequestInvalid,
		"field github.com/lycaon/lycaon/internal/toolexecution.Network.hostResourceSource",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Network)(nil), "expandHostResourceConnections"), Target: rejectCarrier, Branch: "if >"},
	)

	heldTC := baseTC
	heldTC.Invocation.Contract, ok = toolcontract.Lookup("terminal_open")
	if !ok {
		t.Fatal("terminal_open tool contract missing")
	}
	execHeld := newBatch6Executor(t, nil)
	execHeld.Network.SetHostResourceConnectionSource(func(context.Context, []string, hostresources.ProjectContext, []hostresources.ExecutionSurface) (hostresources.ActionResolution, []string) {
		return hostresources.ActionResolution{Connections: hostresources.ConnectionRequest{DirectDestinations: []string{"192.0.2.1:443"}}}, nil
	})
	_, err = execHeld.Invoke(ctx, "terminal_open", map[string]any{
		"command": "echo", "capability_request": map[string]any{"host_resources": []any{"fixture"}},
	}, heldTC)
	recordReject("held terminal denies one-action host resource", err, isolation.CodeDirectIPRequestInvalid,
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.DirectIP",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightSocketCapability"), Target: rejectCarrier})

	// 3. internal/toolexecution/host_resources.go:123 — unsupported non-unix transport.
	execBadTransport := newBatch6Executor(t, nil)
	execBadTransport.Network.SetHostResourceConnectionSource(func(
		context.Context,
		[]string,
		hostresources.ProjectContext,
		[]hostresources.ExecutionSurface,
	) (hostresources.ActionResolution, []string) {
		return hostresources.ActionResolution{
			Connections: hostresources.ConnectionRequest{
				LocalServices: []hostresources.LocalServiceEndpoint{
					{Transport: "tcp", Target: "127.0.0.1:5432"},
				},
			},
		}, nil
	})
	_, err = execBadTransport.Invoke(ctx, "command", map[string]any{
		"command":            "echo hostres",
		"capability_request": map[string]any{"host_resources": []any{"tcp-svc"}},
	}, baseTC)
	recordReject(
		"host_resources unsupported transport",
		err,
		isolation.CodeCapabilityRequestInvalid,
		"field github.com/lycaon/lycaon/internal/hostresources.LocalServiceEndpoint.Transport",
	)

	// 4. internal/toolexecution/direct_ip_capability.go:146 — socks_proxy incompatible with direct_ip.
	execDirectIPSocks := newBatch6Executor(t, nil)
	socksTC := baseTC
	socksTC.Local.SocksProxyEnv = true
	_, err = execDirectIPSocks.Invoke(ctx, "command", map[string]any{
		"command": "echo directip",
		"capability_request": map[string]any{
			"direct_ip": map[string]any{
				"declared_destinations": []any{"1.2.3.4:443"},
			},
		},
	}, socksTC)
	recordReject(
		"direct_ip incompatible with socks_proxy",
		err,
		isolation.CodeSocksProxyInvalid,
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.SocksProxyEnv",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightDirectIPCapability"), Target: rejectCarrier},
	)

	// 5. internal/toolexecution/execution_capability_review.go:65 — evaluatePreSpawn nil (no approvalGate).
	execHostNoGate := newBatch6Executor(t, nil)
	_, err = execHostNoGate.Invoke(ctx, "command", map[string]any{
		"command":            "echo host",
		"capability_request": map[string]any{"host_execution": true},
	}, baseTC)
	recordReject(
		"host_execution without approval gate",
		err,
		isolation.CodeApprovalUnavailable,
		"(*github.com/lycaon/lycaon/internal/toolexecution.Approvals).evaluatePreSpawn",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "reviewExecutionCapabilities"), Target: rejectCarrier},
	)

	hostDecision := &gate.Decision{
		Posture:   gate.PostureBalanced,
		Primary:   api.GateUnobservedChannel,
		ReasonKey: "unobserved_channel:host_execution",
		Cited:     []gate.Fact{{Gate: api.GateUnobservedChannel, Key: "boundary.execution", Value: "host_execution", Source: "host"}},
	}

	// 6. internal/toolexecution/execution_capability_review.go:149 —
	// checkpoint rejected -> SANDBOX_EXECUTION_CAPABILITY_DENIED.
	execHostRejected := newBatch6Executor(t, nil)
	execHostRejected.Approvals.SetCheckpointManager(
		ctx,
		batch6StubCheckpointManager{final: &hitl.CheckpointResponse{Status: hitl.DecisionStatusRejected}},
		batch6StubApprovalGate{result: &hitl.ApprovalResult{Decision: hostDecision}},
	)
	t.Cleanup(func() { _ = execHostRejected.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execHostRejected.Invoke(ctx, "command", map[string]any{
		"command":            "echo host",
		"capability_request": map[string]any{"host_execution": true},
	}, baseTC)
	recordReject(
		"host_execution checkpoint rejected",
		err,
		isolation.CodeExecutionCapabilityDenied,
		"github.com/lycaon/lycaon/internal/hitl.CheckpointAuthorizes",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "awaitExecutionCapability"), Target: executionPackage + ".isolationCheckpointReject"},
	)

	// 7. internal/toolexecution/approval_plan_reject.go:48 — checkpoint expired -> SANDBOX_APPROVAL_UNAVAILABLE.
	execHostExpired := newBatch6Executor(t, nil)
	execHostExpired.Approvals.SetCheckpointManager(
		ctx,
		batch6StubCheckpointManager{final: &hitl.CheckpointResponse{Status: hitl.DecisionStatusExpired}},
		batch6StubApprovalGate{result: &hitl.ApprovalResult{Decision: hostDecision}},
	)
	t.Cleanup(func() { _ = execHostExpired.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execHostExpired.Invoke(ctx, "command", map[string]any{
		"command":            "echo host",
		"capability_request": map[string]any{"host_execution": true},
	}, baseTC)
	recordReject(
		"host_execution checkpoint expired",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/hitl.CheckpointResponse.Status",
		rejectinventory.Source{Function: executionPackage + ".isolationCheckpointReject", Target: rejectCarrier},
	)

	hostArgs := map[string]any{"command": "echo host", "capability_request": map[string]any{"host_execution": true}}
	_, err = execHostExpired.Invoke(hitl.WithApprovalPreparation(ctx), "command", hostArgs, baseTC)
	var prepared *hitl.PreparedApproval
	if !errors.As(err, &prepared) {
		t.Fatalf("prepare host approval: %v", err)
	}
	unanswered := hitl.WithPreparedApprovalAnswer(ctx, []*hitl.PreparedApproval{prepared}, nil)
	_, err = execHostExpired.Invoke(unanswered, "command", hostArgs, baseTC)
	recordReject("missing prepared decision", err, isolation.CodeApprovalUnavailable,
		"param github.com/lycaon/lycaon/internal/toolexecution.isolationCheckpointReject.final",
		rejectinventory.Source{Function: executionPackage + ".isolationCheckpointReject", Target: rejectCarrier, Branch: "if =="})

	// 9. internal/toolexecution/process_review.go:33 — ProcessReview with no approval gate.
	execProcNoGate := newBatch6Executor(t, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		return "", tc.Execution.ProcessReview(ctx, "list", nil)
	})
	_, err = execProcNoGate.Invoke(ctx, "command", map[string]any{"command": "ps"}, baseTC)
	recordReject(
		"process_review without approval gate",
		err,
		isolation.CodeApprovalUnavailable,
		"(*github.com/lycaon/lycaon/internal/toolexecution.Approvals).evaluatePreSpawn",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "processReviewer"), Target: rejectCarrier},
	)

	// 10. internal/toolexecution/file_change_review_gate.go:97 — FileChangeReview denied by approval gate.
	outsideFile := filepath.Join(t.TempDir(), "denied.txt")
	execFileDeny := newBatch6Executor(t, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		return "", tc.Files.FileChangeReview(ctx, []tools.FileChange{{Path: outsideFile}})
	})
	execFileDeny.Approvals.SetCheckpointManager(
		ctx,
		nil,
		batch6StubApprovalGate{result: &hitl.ApprovalResult{
			Denied:      true,
			DenyCode:    hitl.CodeApprovalRuleDenied,
			DenySubject: outsideFile,
		}},
	)
	t.Cleanup(func() { _ = execFileDeny.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execFileDeny.Invoke(ctx, "command", map[string]any{"command": "echo write"}, baseTC)
	recordReject(
		"file_change_review denied by approval gate",
		err,
		hitl.CodeApprovalRuleDenied,
		"(github.com/lycaon/lycaon/internal/hitl.ApprovalGate).Evaluate",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "fileChangeReviewer"), Target: rejectCarrier},
	)

	return witnesses
}

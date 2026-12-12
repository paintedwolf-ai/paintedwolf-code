package contract

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type batch7StubApprovalGate struct {
	hitl.ApprovalGate
	result *hitl.ApprovalResult
}

func (g batch7StubApprovalGate) Evaluate(
	context.Context,
	hitl.ProposedAction,
) (*hitl.ApprovalResult, error) {
	return g.result, nil
}

func (g batch7StubApprovalGate) GrantOffers(
	hitl.ProposedAction,
	*hitl.ApprovalResult,
) []hitl.ApprovalGrantOffer {
	return nil
}

func (g batch7StubApprovalGate) AbsorbedGrantOffers(
	hitl.ProposedAction,
	*hitl.ApprovalResult,
) []hitl.ApprovalGrantOffer {
	return nil
}

func (g batch7StubApprovalGate) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, false
}

func (g batch7StubApprovalGate) GrantCovers(hitl.ProposedAction) bool { return false }

func (g batch7StubApprovalGate) NoteAskQuietSuppressed(string, string) {}

func (g batch7StubApprovalGate) SecretFingerprintsCovered(string, string, string, string, []string) bool {
	return false
}

func (g batch7StubApprovalGate) SecretRedactionStanding(string, []string) bool { return false }

type batch7StubCheckpointManager struct {
	hitl.CheckpointManager
	final *hitl.CheckpointResponse
}

func (m batch7StubCheckpointManager) RequestCheckpoint(
	context.Context,
	hitl.CheckpointRequest,
) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "batch7-cp-1",
		Status:       hitl.DecisionStatusPending,
	}, nil
}

func (m batch7StubCheckpointManager) PollCheckpoint(
	context.Context,
	string,
) (*hitl.CheckpointResponse, error) {
	return m.final, nil
}

func (m batch7StubCheckpointManager) ApprovalReviewSuppressed(
	context.Context,
	string,
	string,
) (bool, error) {
	return false, nil
}

func (m batch7StubCheckpointManager) SessionApprovalDenied(
	context.Context,
	string,
) (bool, error) {
	return false, nil
}

func newBatch7Executor(t *testing.T) *toolexecution.Executor {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("command", func(
		context.Context,
		map[string]any,
		tools.ToolContext,
	) (string, error) {
		t.Fatal("unexpected tool dispatch: expected pre-invoke refusal")
		return "", nil
	}); err != nil {
		t.Fatalf("register command: %v", err)
	}
	return toolexecution.NewExecutor(nil, reg, "implement")
}

func collectBatch7AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses refusalWitnesses

	ctx := t.Context()
	projectRoot := t.TempDir()
	cmdContract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command tool contract missing")
	}
	baseTC := tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "batch7-chat", ToolCallID: "call-batch7"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectRoot, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}

	gateDecision := &gate.Decision{
		Posture:   gate.PostureBalanced,
		Primary:   api.GateUnobservedChannel,
		ReasonKey: "unobserved_channel:capability",
		Cited: []gate.Fact{{
			Gate:   api.GateUnobservedChannel,
			Key:    "boundary.execution",
			Value:  "capability",
			Source: "host",
		}},
	}
	directIPArgs := map[string]any{
		"command": "curl 1.2.3.4",
		"capability_request": map[string]any{
			"direct_ip": map[string]any{
				"declared_destinations": []any{"1.2.3.4:443"},
			},
		},
	}

	execDirectIPNoRuntime := newBatch7Executor(t)
	execDirectIPNoRuntime.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status: hitl.DecisionStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execDirectIPNoRuntime.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err := execDirectIPNoRuntime.Invoke(ctx, "command", directIPArgs, baseTC)
	witnesses.record(t,
		"direct_ip missing runtime authorization",
		err,
		isolation.CodeDirectIPAuthorizationChanged,
		"field github.com/lycaon/lycaon/internal/toolexecution.Capabilities.directIPRuntime",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightDirectIPCapability"), Target: rejectCarrier},
	)

	// A settled checkpoint without a grant refuses the call. Exercise the
	// lifecycle for each terminal status supplied by the wire vocabulary.
	execDirectIPPrep := newBatch7Executor(t)
	execDirectIPPrep.Approvals.SetCheckpointManager(ctx, batch7StubCheckpointManager{},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}})
	t.Cleanup(func() { _ = execDirectIPPrep.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execDirectIPPrep.Invoke(hitl.WithApprovalPreparation(ctx), "command", directIPArgs, baseTC)
	var preparedDirectIP *hitl.PreparedApproval
	if !errors.As(err, &preparedDirectIP) {
		t.Fatalf("prepare direct_ip approval: %v", err)
	}
	for _, status := range api.AllCheckpointStatusValues() {
		if status == api.CheckpointStatusPending {
			continue
		}
		exec := newBatch7Executor(t)
		final := &hitl.CheckpointResponse{Status: hitl.DecisionStatus(status)}
		exec.Approvals.SetCheckpointManager(ctx, batch7StubCheckpointManager{final: final},
			batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}})
		t.Cleanup(func() { _ = exec.Approvals.ReleaseEgressResolver(context.Background()) })
		var phase tools.DirectIPLifecyclePhase
		exec.Capabilities.SetDirectIPLifecycleHook(func(ev tools.DirectIPLifecycleEvent) { phase = ev.Phase })
		answeredCtx := hitl.WithPreparedApprovalAnswer(ctx, []*hitl.PreparedApproval{preparedDirectIP}, final)
		_, err := exec.Invoke(answeredCtx, "command", directIPArgs, baseTC)
		if phase != tools.DirectIPLifecycleDenied {
			t.Fatalf("%s: network lifecycle ended with %s", status, phase)
		}
		source := rejectinventory.Source{Function: executionPackage + ".isolationCheckpointReject", Target: rejectCarrier}
		decision := "field github.com/lycaon/lycaon/internal/hitl.CheckpointResponse.Status"
		code := isolation.CodeApprovalUnavailable
		if status == api.CheckpointStatusApproved || status == api.CheckpointStatusRejected {
			decision = rejectinventory.DecisionIdentity(hitl.CheckpointAuthorizes)
			code = isolation.CodeDirectIPDenied
			source = rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "awaitDirectIPCapability"), Target: executionPackage + ".isolationCheckpointReject"}
		}
		witnesses.record(t, string(status), err, code, decision, source)
	}

	sockDir, mkErr := os.MkdirTemp("/tmp", "b7-") //nolint:usetesting // Kernel Unix socket addresses are bounded.
	if mkErr != nil {
		t.Fatalf("mktemp socket dir: %v", mkErr)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s.sock")
	ln, listenErr := net.Listen("unix", sockPath)
	if listenErr != nil {
		t.Fatalf("listen unix socket: %v", listenErr)
	}
	t.Cleanup(func() { _ = ln.Close() })

	sockArgs := map[string]any{
		"command":            "echo sock",
		"capability_request": map[string]any{"socket_paths": []any{sockPath}},
	}
	sockFinal := &hitl.CheckpointResponse{
		Status:     hitl.DecisionStatusRejected,
		ResolvedBy: authzledger.ResolvedByHuman,
	}
	execSockRejected := newBatch7Executor(t)
	execSockRejected.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: sockFinal},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execSockRejected.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execSockRejected.Invoke(hitl.WithApprovalPreparation(ctx), "command", sockArgs, baseTC)
	var preparedSock *hitl.PreparedApproval
	if !errors.As(err, &preparedSock) {
		t.Fatalf("prepare socket approval: %v", err)
	}
	_, err = execSockRejected.Invoke(hitl.WithPreparedApprovalAnswer(ctx, []*hitl.PreparedApproval{preparedSock}, sockFinal), "command", sockArgs, baseTC)
	witnesses.record(t,
		"socket_approval checkpoint rejected",
		err,
		isolation.CodeSocketPathDenied,
		"github.com/lycaon/lycaon/internal/hitl.CheckpointAuthorizes",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "awaitSocketCapabilities"), Target: executionPackage + ".isolationCheckpointReject"},
	)

	execPreparedStale := newBatch7Executor(t)
	execPreparedStale.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status: hitl.DecisionStatusRejected,
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execPreparedStale.Approvals.ReleaseEgressResolver(context.Background()) })
	preparedCtx := hitl.WithPreparedApprovalAnswer(ctx, nil, nil)
	_, err = execPreparedStale.Invoke(preparedCtx, "command", directIPArgs, baseTC)
	witnesses.record(t,
		"prepared approval answers changed before execution",
		err,
		isolation.CodeApprovalUnavailable,
		"github.com/lycaon/lycaon/internal/hitl.HasPreparedApprovalAnswers",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Approvals)(nil), "raiseAndWaitToolApproval"), Target: rejectCarrier},
	)

	combinedCapArgs := map[string]any{
		"command": "echo combined",
		"capability_request": map[string]any{
			"socket_paths": []any{sockPath},
			"direct_ip": map[string]any{
				"declared_destinations": []any{"1.2.3.4:443"},
			},
		},
	}

	execCombinedNonHuman := newBatch7Executor(t)
	execCombinedNonHuman.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status:     hitl.DecisionStatusRejected,
			ResolvedBy: authzledger.ResolvedByPolicy,
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execCombinedNonHuman.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execCombinedNonHuman.Invoke(ctx, "command", combinedCapArgs, baseTC)
	nonHuman := toolrejection.AsToolReject(err)
	if nonHuman == nil || nonHuman.Data["approval_refused_automatically"] != true || nonHuman.Data["path"] != sockPath {
		t.Fatalf("combined policy refusal = %+v", nonHuman)
	}
	combined := executionPackage + ".reviewPreInvokeApprovals"
	witnesses.record(t, "combined invocation capability non-human refusal", err, isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/hitl.CheckpointResponse.Status",
		rejectinventory.Source{Function: combined, Target: executionPackage + ".approvalRefusalReject"})

	execCombinedHuman := newBatch7Executor(t)
	execCombinedHuman.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status:     hitl.DecisionStatusRejected,
			ResolvedBy: authzledger.ResolvedByHuman,
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execCombinedHuman.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execCombinedHuman.Invoke(ctx, "command", combinedCapArgs, baseTC)
	human := toolrejection.AsToolReject(err)
	if human == nil || human.Data["path"] != sockPath {
		t.Fatalf("combined human refusal = %+v", human)
	}
	witnesses.record(t, "combined invocation capability human refusal", err, isolation.CodeSocketPathDenied,
		rejectinventory.DecisionIdentity(hitl.CheckpointAuthorizes),
		rejectinventory.Source{Function: combined, Target: executionPackage + ".isolationCheckpointReject"})

	return witnesses
}

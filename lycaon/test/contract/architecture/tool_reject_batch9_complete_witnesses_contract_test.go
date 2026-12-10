package contract

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type batch9StubApprovalGate struct {
	hitl.ApprovalGate
	result *hitl.ApprovalResult
}

func (g batch9StubApprovalGate) Evaluate(
	context.Context,
	hitl.ProposedAction,
) (*hitl.ApprovalResult, error) {
	return g.result, nil
}

func (g batch9StubApprovalGate) GrantOffers(
	hitl.ProposedAction,
	*hitl.ApprovalResult,
) []hitl.ApprovalGrantOffer {
	return nil
}

func (g batch9StubApprovalGate) AbsorbedGrantOffers(
	hitl.ProposedAction,
	*hitl.ApprovalResult,
) []hitl.ApprovalGrantOffer {
	return nil
}

func (g batch9StubApprovalGate) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, false
}

type batch9StubCheckpointManager struct {
	hitl.CheckpointManager
	final *hitl.CheckpointResponse
}

func (m batch9StubCheckpointManager) RequestCheckpoint(
	context.Context,
	hitl.CheckpointRequest,
) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{
		CheckpointID: "batch9-cp-1",
		Status:       hitl.DecisionStatusPending,
	}, nil
}

func (m batch9StubCheckpointManager) PollCheckpoint(
	context.Context,
	string,
) (*hitl.CheckpointResponse, error) {
	return m.final, nil
}

func (m batch9StubCheckpointManager) ApprovalReviewSuppressed(
	context.Context,
	string,
	string,
) (bool, error) {
	return false, nil
}

func (m batch9StubCheckpointManager) SessionApprovalDenied(
	context.Context,
	string,
) (bool, error) {
	return false, nil
}

func collectBatch9AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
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

	// 1. socket_capability.go:206 — socket approved without runtime permit.
	sockDir, mkErr := os.MkdirTemp("/tmp", "b9-") //nolint:usetesting // Short socket path.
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

	reg := tools.NewDefaultRegistry()
	if err := reg.Register("command", func(
		context.Context,
		map[string]any,
		tools.ToolContext,
	) (string, error) {
		t.Fatal("unexpected tool dispatch: expected socket runtime refusal")
		return "", nil
	}); err != nil {
		t.Fatalf("register command: %v", err)
	}
	gateDecision := &gate.Decision{
		Posture:   gate.PostureBalanced,
		Primary:   api.GateUnobservedChannel,
		ReasonKey: "unobserved_channel:socket",
		Cited: []gate.Fact{{
			Gate:   api.GateUnobservedChannel,
			Key:    "boundary.socket",
			Value:  "unix",
			Source: "host",
		}},
	}
	approvedResp := &hitl.CheckpointResponse{
		Status: hitl.DecisionStatusApproved,
		Result: &hitl.DecisionResult{Approved: true},
	}
	execSockNoRuntime := toolexecution.NewExecutor(nil, reg, "implement")
	execSockNoRuntime.Approvals.SetCheckpointManager(
		ctx,
		batch9StubCheckpointManager{final: approvedResp},
		batch9StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execSockNoRuntime.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err := execSockNoRuntime.Invoke(ctx, "command", map[string]any{
		"command":            "echo sock",
		"capability_request": map[string]any{"socket_paths": []any{sockPath}},
	}, tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "b9-chat", ToolCallID: "call-b9"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectRoot, IsPrimary: true}},
			ActiveRootID: "root",
		},
	})
	recordReject(
		"socket_capability missing runtime authorization",
		err,
		isolation.CodeSocketPathChanged,
		"github.com/lycaon/lycaon/internal/capabilitygrants.GrantAuthorized",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightSocketCapability"), Target: rejectCarrier},
	)

	// 2 & 3. session/sandbox_ask_broker.go:88,92 — prepared approval paths.
	protectedDir := t.TempDir()
	protectedFile := filepath.Join(protectedDir, "secret.txt")
	if err := os.WriteFile(protectedFile, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write protected file: %v", err)
	}
	broker := &session.WriteRootCheckpointBroker{
		Checkpoints: batch9StubCheckpointManager{final: approvedResp},
		ReadRuntime: approvalstate.NewSandboxPathGrantRuntime(),
	}
	readAsk := command.SandboxReadPathAsk{
		SessionID:        "b9-chat",
		ToolCallID:       "call-b9-read",
		ProjectDir:       projectRoot,
		ProposedReadPath: protectedFile,
		ReadDenyPaths:    []string{protectedDir},
	}

	// Capture the exact PreparedApproval so PreparedApprovalAnswer matches.
	_, prepErr := broker.AuthorizeRead(hitl.WithApprovalPreparation(ctx), readAsk)
	var prepared *hitl.PreparedApproval
	if !errors.As(prepErr, &prepared) || prepared == nil {
		t.Fatalf("prepare read_path approval: expected *hitl.PreparedApproval, got %v", prepErr)
	}
	matchedCtx := hitl.WithPreparedApprovalAnswer(
		ctx,
		[]*hitl.PreparedApproval{prepared},
		approvedResp,
	)
	_, err = broker.AuthorizeRead(matchedCtx, readAsk)
	recordReject(
		"sandbox_ask_broker prepared read_path did not install authority",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/hitl.ApprovalSubject.Kind",
	)

	unmatchedCtx := hitl.WithPreparedApprovalAnswer(ctx, nil, nil)
	_, err = broker.AuthorizeRead(unmatchedCtx, readAsk)
	recordReject(
		"sandbox_ask_broker reviewed capabilities changed before execution",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/session.sandboxAskRequest.BuildCard",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/session.awaitSandboxAsk", Target: rejectCarrier, Branch: "if HasPreparedApprovalAnswers"},
	)

	// 4. session/control_plane_review.go:122 — approved without permit.
	tempCfg := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, tempCfg)
	cpFile := filepath.Join(tempCfg, "vault.db")
	if err := os.WriteFile(cpFile, []byte("cp"), 0o600); err != nil {
		t.Fatalf("write control-plane fixture: %v", err)
	}
	cpAsk := command.SandboxReadPathAsk{
		SessionID:        "b9-chat",
		ToolCallID:       "call-b9-cp",
		ToolName:         "command",
		ProjectDir:       projectRoot,
		ProposedReadPath: cpFile,
	}
	_, err = broker.AuthorizeRead(ctx, cpAsk)
	recordReject(
		"control_plane_review approved without installed permit",
		err,
		isolation.CodeApprovalUnavailable,
		"(*github.com/lycaon/lycaon/internal/session/approvalstate.SandboxPathGrantRuntime).ControlPlaneAccess",
	)

	return witnesses
}

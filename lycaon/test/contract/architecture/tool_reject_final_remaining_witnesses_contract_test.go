package contract

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"

	"github.com/lycaon/lycaon/internal/policycode"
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

// batch7AuthorityScope selects the 9 remaining direct-IP, socket-approval,
// prepared-approval, and combined invocation-capability refusal sites
// (strictly disjoint from PRs #3122, #3129, #3130, #3134, #3137, and #3138).
func batch7AuthorityScope(site rejectinventory.Site) bool {
	switch site.Rel {
	case "internal/toolexecution/socket_approval.go",
		"internal/toolexecution/executor_tool_approval.go",
		"internal/toolexecution/invocation_capability_review.go":
		return true
	case "internal/toolexecution/direct_ip_capability.go":
		return site.Line == 240 ||
			site.Line == 409 ||
			site.Line == 419 ||
			site.Line == 433 ||
			site.Line == 435
	default:
		return false
	}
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
	var witnesses []rejectinventory.Witness
	recordReject := func(name string, err error, wantCode, decision string) {
		t.Helper()
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject == nil {
			t.Fatalf("%s: expected *toolrejection.ToolReject, got %v", name, err)
		}
		if reject.Code.String() != wantCode {
			t.Fatalf("%s: reject code = %q, want %q", name, reject.Code, wantCode)
		}
		witnesses = append(witnesses, rejectinventory.Witness{
			Code:     reject.Code.String(),
			Decision: decision,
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

	// 1. direct_ip_capability.go:240 — approved without runtime permit.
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
	recordReject(
		"direct_ip missing runtime authorization",
		err,
		policycode.SandboxDirectIpAuthorizationChanged.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Capabilities.directIPRuntime",
	)

	// 2. direct_ip_capability.go:409,419,433 — checkpoint rejected.
	execDirectIPRejected := newBatch7Executor(t)
	execDirectIPRejected.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status:     hitl.DecisionStatusRejected,
			ResolvedBy: authzledger.ResolvedByHuman,
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execDirectIPRejected.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execDirectIPRejected.Invoke(ctx, "command", directIPArgs, baseTC)
	recordReject(
		"direct_ip checkpoint rejected",
		err,
		policycode.SandboxDirectIpDenied.String(),
		"field github.com/lycaon/lycaon/internal/hitl.CheckpointResponse.Status",
	)

	// 3. direct_ip_capability.go:435 — default branch (approved without Result.Approved).
	execDirectIPDefault := newBatch7Executor(t)
	execDirectIPDefault.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status: hitl.DecisionStatusApproved,
			Result: &hitl.DecisionResult{Approved: false},
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execDirectIPDefault.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execDirectIPDefault.Invoke(ctx, "command", directIPArgs, baseTC)
	recordReject(
		"direct_ip checkpoint unapproved default branch",
		err,
		policycode.SandboxDirectIpDenied.String(),
		"github.com/lycaon/lycaon/internal/hitl.NewApprovalPlan",
	)

	// 4. socket_approval.go:132 — socket checkpoint rejected.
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

	execSockRejected := newBatch7Executor(t)
	execSockRejected.Approvals.SetCheckpointManager(
		ctx,
		batch7StubCheckpointManager{final: &hitl.CheckpointResponse{
			Status:     hitl.DecisionStatusRejected,
			ResolvedBy: authzledger.ResolvedByHuman,
		}},
		batch7StubApprovalGate{result: &hitl.ApprovalResult{Decision: gateDecision}},
	)
	t.Cleanup(func() { _ = execSockRejected.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execSockRejected.Invoke(ctx, "command", map[string]any{
		"command":            "echo sock",
		"capability_request": map[string]any{"socket_paths": []any{sockPath}},
	}, baseTC)
	recordReject(
		"socket_approval checkpoint rejected",
		err,
		policycode.SandboxSocketPathDenied.String(),
		"github.com/lycaon/lycaon/internal/hitl.CheckpointAuthorizes",
	)

	// 5. executor_tool_approval.go:104 — stale prepared approval answers.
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
	recordReject(
		"prepared approval answers changed before execution",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"github.com/lycaon/lycaon/internal/hitl.HasPreparedApprovalAnswers",
	)

	// 6. invocation_capability_review.go:107,109 — combined capability review rejected.
	combinedCapArgs := map[string]any{
		"command": "echo combined",
		"capability_request": map[string]any{
			"host_execution": true,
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
	recordReject(
		"combined invocation capability non-human refusal",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"(*github.com/lycaon/lycaon/internal/toolexecution.Approvals).raiseAndWaitToolApproval",
	)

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
	var combReject *toolrejection.ToolReject
	if !errors.As(err, &combReject) || combReject == nil {
		t.Fatalf("combined invocation capability human refusal: got %v", err)
	}
	witnesses = append(witnesses, rejectinventory.Witness{
		Code:     combReject.Code.String(),
		Decision: "(*github.com/lycaon/lycaon/internal/toolexecution.Approvals).raiseAndWaitToolApproval",
	})

	return witnesses
}

// TestBatch7RemainingHITLRefusalSitesHaveExecutableWitnesses enforces real
// production occurrence witnesses across direct-IP, socket-approval,
// prepared-approval, and combined invocation-capability refusal sites.
func TestBatch7RemainingHITLRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	inv := scanToolRejectEmission(t)
	scoped := 0
	for _, site := range inv.Sites {
		if site.Authority && batch7AuthorityScope(site) {
			scoped++
		}
	}
	if scoped != 9 {
		t.Fatalf("expected 9 batch-7 authority refusal sites, found %d", scoped)
	}

	witnesses := collectBatch7AuthorityWitnesses(t)
	unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch7AuthorityScope, witnesses)
	if len(unwitnessed) > 0 {
		for _, finding := range unwitnessed {
			t.Errorf("unwitnessed batch-7 authority refusal site: %s", finding)
		}
	}
}

// TestBatch7RemainingHITLRefusalWitnessGateDetectsUnwitnessedSite is the
// negative control proving that dropping a required witness fails the gate
// and names the exact unwitnessed file and refusal code.
func TestBatch7RemainingHITLRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	inv := scanToolRejectEmission(t)
	witnesses := collectBatch7AuthorityWitnesses(t)

	for _, drop := range []struct {
		name     string
		code     string
		decision string
		wantFile string
	}{
		{
			name:     "drop socket_approval CheckpointAuthorizes witness",
			code:     policycode.SandboxSocketPathDenied.String(),
			decision: "github.com/lycaon/lycaon/internal/hitl.CheckpointAuthorizes",
			wantFile: "internal/toolexecution/socket_approval.go",
		},
		{
			name:     "drop executor_tool_approval HasPreparedApprovalAnswers witness",
			code:     policycode.SandboxApprovalUnavailable.String(),
			decision: "github.com/lycaon/lycaon/internal/hitl.HasPreparedApprovalAnswers",
			wantFile: "internal/toolexecution/executor_tool_approval.go",
		},
	} {
		t.Run(drop.name, func(t *testing.T) {
			reduced := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
				return w.Code == drop.code && w.Decision == drop.decision
			})
			unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch7AuthorityScope, reduced)
			if len(unwitnessed) != 1 {
				t.Fatalf(
					"dropping (%s, %s) produced %d findings, want 1: %v",
					drop.code, drop.decision, len(unwitnessed), unwitnessed,
				)
			}
			if !strings.Contains(unwitnessed[0].String(), drop.wantFile) {
				t.Fatalf("expected finding for %s, got %s", drop.wantFile, unwitnessed[0])
			}
		})
	}
}

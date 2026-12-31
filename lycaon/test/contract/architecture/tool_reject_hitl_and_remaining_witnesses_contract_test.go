package contract

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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

func (g batch6StubApprovalGate) GrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return nil, nil
}

func (g batch6StubApprovalGate) AbsorbedGrantOffers(hitl.ProposedAction, *hitl.ApprovalResult) ([]hitl.ApprovalGrantOffer, error) {
	return nil, nil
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
		Status:       api.CheckpointStatusPending,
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
	var witnesses refusalWitnesses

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

	execNoHostRes := newBatch6Executor(t, nil)
	_, err := execNoHostRes.Invoke(ctx, "command", map[string]any{
		"command":            "echo hostres",
		"capability_request": map[string]any{"host_resources": []any{"db"}},
	}, baseTC)
	witnesses.record(t,
		"host_resources without catalog source",
		err,
		policycode.SandboxCapabilityRequestInvalid.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Network.hostResourceSource",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Network)(nil), "expandHostResourceConnections"), Target: rejectCarrier, Branch: "if =="},
	)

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
	witnesses.record(t,
		"host_resources unmet",
		err,
		policycode.SandboxCapabilityRequestInvalid.String(),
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
	witnesses.record(t, "held terminal denies one-action host resource", err, policycode.SandboxDirectIpRequestInvalid.String(),
		"field github.com/lycaon/lycaon/internal/capabilityrequest.CapabilityRequest.DirectIP",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightSocketCapability"), Target: rejectCarrier})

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
	witnesses.record(t,
		"host_resources unsupported transport",
		err,
		policycode.SandboxCapabilityRequestInvalid.String(),
		"field github.com/lycaon/lycaon/internal/hostresources.LocalServiceEndpoint.Transport",
	)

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
	witnesses.record(t,
		"direct_ip incompatible with socks_proxy",
		err,
		policycode.SandboxSocksProxyInvalid.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.SocksProxyEnv",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightDirectIPCapability"), Target: rejectCarrier},
	)

	execHostNoGate := newBatch6Executor(t, nil)
	_, err = execHostNoGate.Invoke(ctx, "command", map[string]any{
		"command":            "echo host",
		"capability_request": map[string]any{"host_execution": true},
	}, baseTC)
	witnesses.record(t,
		"host_execution without approval gate",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"(*github.com/lycaon/lycaon/internal/toolexecution.Approvals).evaluatePreSpawn",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "reviewExecutionCapabilities"), Target: rejectCarrier},
	)

	hostDecision := &gate.Decision{
		Posture:   gate.PostureBalanced,
		Primary:   api.GateUnobservedChannel,
		ReasonKey: "unobserved_channel:host_execution",
		Cited:     []gate.Fact{{Gate: api.GateUnobservedChannel, Key: "boundary.execution", Value: "host_execution", Source: "host"}},
	}

	execHostRejected := newBatch6Executor(t, nil)
	execHostRejected.Approvals.SetCheckpointManager(
		ctx,
		batch6StubCheckpointManager{final: &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman}},
		batch6StubApprovalGate{result: &hitl.ApprovalResult{Decision: hostDecision}},
	)
	t.Cleanup(func() { _ = execHostRejected.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execHostRejected.Invoke(ctx, "command", map[string]any{
		"command":            "echo host",
		"capability_request": map[string]any{"host_execution": true},
	}, baseTC)
	witnesses.record(t,
		"host_execution checkpoint rejected",
		err,
		policycode.SandboxExecutionCapabilityDenied.String(),
		"github.com/lycaon/lycaon/internal/hitl.CheckpointAuthorizes",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "awaitExecutionCapability"), Target: executionPackage + ".isolationCheckpointReject"},
	)

	execHostExpired := newBatch6Executor(t, nil)
	execHostExpired.Approvals.SetCheckpointManager(
		ctx,
		batch6StubCheckpointManager{final: &hitl.CheckpointResponse{Status: api.CheckpointStatusExpired}},
		batch6StubApprovalGate{result: &hitl.ApprovalResult{Decision: hostDecision}},
	)
	t.Cleanup(func() { _ = execHostExpired.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execHostExpired.Invoke(ctx, "command", map[string]any{
		"command":            "echo host",
		"capability_request": map[string]any{"host_execution": true},
	}, baseTC)
	witnesses.record(t,
		"host_execution checkpoint expired",
		err,
		policycode.SandboxApprovalUnavailable.String(),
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
	witnesses.record(t, "missing prepared decision", err, policycode.SandboxApprovalUnavailable.String(),
		"param github.com/lycaon/lycaon/internal/toolexecution.isolationCheckpointReject.final",
		rejectinventory.Source{Function: executionPackage + ".isolationCheckpointReject", Target: rejectCarrier, Branch: "if =="})

	execProcNoGate := newBatch6Executor(t, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		return "", tc.Execution.ProcessReview(ctx, "list", nil)
	})
	_, err = execProcNoGate.Invoke(ctx, "command", map[string]any{"command": "ps"}, baseTC)
	witnesses.record(t,
		"process_review without approval gate",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"(*github.com/lycaon/lycaon/internal/toolexecution.Approvals).evaluatePreSpawn",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.ProcessAuthority)(nil), "processReviewer"), Target: rejectCarrier},
	)

	outsideFile := filepath.Join(t.TempDir(), "denied.txt")
	execFileDeny := newBatch6Executor(t, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		return "", tc.Files.FileChangeReview(ctx, []tools.FileChange{{Path: outsideFile}})
	})
	execFileDeny.Approvals.SetCheckpointManager(
		ctx,
		nil,
		batch6StubApprovalGate{result: &hitl.ApprovalResult{
			Denied:      true,
			DenyCode:    policycode.ApprovalRuleDenied,
			DenySubject: outsideFile,
		}},
	)
	t.Cleanup(func() { _ = execFileDeny.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execFileDeny.Invoke(ctx, "command", map[string]any{"command": "echo write"}, baseTC)
	witnesses.record(t,
		"file_change_review denied by approval gate",
		err,
		policycode.ApprovalRuleDenied.String(),
		"(github.com/lycaon/lycaon/internal/hitl.ApprovalGate).Evaluate",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "fileChangeReviewer"), Target: rejectCarrier},
	)

	// Witness for toolrejection.AsToolReject(*hitl.CreationError) -> SYSTEM_PATH_UNAVAILABLE.
	blockerFile := filepath.Join(t.TempDir(), "not-a-dir")
	testutil.FailErr(t, "write non-directory parent", os.WriteFile(blockerFile, []byte("x"), 0o600))
	uncreatableTarget := filepath.Join(blockerFile, "child.txt")
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)
	testutil.FailErr(t, "set balanced posture", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureBalanced}))
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	writeReg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register write", writeReg.Register("write", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		t.Fatal("unexpected write dispatch: expected creation refusal before checkpoint")
		return "", nil
	}))
	writeBoundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{
		ID:    "implement",
		Tools: map[string]bool{"write": true},
	}})
	execCreationRefused := toolexecution.NewExecutor(
		toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(writeBoundary), ruleGate),
		writeReg,
		"implement",
	)
	execCreationRefused.Approvals.SetCheckpointManager(ctx, batch6StubCheckpointManager{}, ruleGate)
	t.Cleanup(func() { _ = execCreationRefused.Approvals.ReleaseEgressResolver(context.Background()) })
	writeContract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("write tool contract missing")
	}
	writeTC := baseTC
	writeTC.Invocation.Contract = writeContract
	writeTC.Identity.ProjectID = "batch6-proj"
	_, err = execCreationRefused.Invoke(ctx, "write", map[string]any{"path": uncreatableTarget, "content": "hi"}, writeTC)
	witnesses.record(t,
		"creation unavailable parent before approval",
		err,
		policycode.SystemPathUnavailable.String(),
		"param github.com/lycaon/lycaon/internal/toolrejection.AsToolReject.err",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/toolrejection.AsToolReject", Target: rejectCarrier},
	)

	// Witness for projectpaths.globRefusal -> SYSTEM_PATH_UNAVAILABLE.
	lockedDir := filepath.Join(projectRoot, "locked-glob")
	testutil.FailErr(t, "mkdir locked-glob", os.Mkdir(lockedDir, 0o755))
	testutil.FailErr(t, "write locked child", os.WriteFile(filepath.Join(lockedDir, "x.txt"), nil, 0o600))
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })
	testutil.FailErr(t, "chmod locked-glob 0311", os.Chmod(lockedDir, 0o311))
	execGlobRefused := newBatch6Executor(t, func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		paths, pErr := projectpaths.NewProgramPaths(ctx, nil, tc, "")
		if pErr != nil {
			return "", pErr
		}
		_, mErr := commandsurface.MatchGlob(ctx, projectpaths.GlobFiles{Paths: paths}, "locked-glob/*.txt", &commandsurface.GlobBudget{Matches: 100, Visits: 100})
		return "", mErr
	})
	_, err = execGlobRefused.Invoke(ctx, "command", map[string]any{"command": "ls locked-glob/*.txt"}, baseTC)
	witnesses.record(t,
		"glob listing refused by os permissions",
		err,
		policycode.SystemPathUnavailable.String(),
		"github.com/lycaon/lycaon/internal/osrefusal.Classify",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/tools/projectpaths.globRefusal", Target: rejectCarrier},
	)

	return witnesses
}

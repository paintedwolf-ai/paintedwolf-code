package contract

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type batch4StubApprovalGate struct {
	hitl.ApprovalGate
	result *hitl.ApprovalResult
}

func (batch4StubApprovalGate) ReadHolds(context.Context, hitl.ProposedAction) *hitl.ReadHolds {
	return nil
}

func (g batch4StubApprovalGate) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	return g.result, nil
}

// batch4AskPolicy requires a person's approval for every call.
type batch4AskPolicy struct{}

func (batch4AskPolicy) Evaluate(context.Context, platform.PolicyContext) (*platform.PolicyDecision, error) {
	return &platform.PolicyDecision{RequiresApproval: true}, nil
}

func collectBatch4AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses refusalWitnesses

	ctx := t.Context()

	watchReg := tools.NewDefaultRegistry()
	if err := watch.RegisterWatchTools(watchReg, watch.ToolDeps{}); err != nil {
		t.Fatalf("RegisterWatchTools: %v", err)
	}
	_, err := watchReg.Run(ctx, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "port_ready", "port": float64(8080)}},
	}, tools.ToolContext{})
	witnesses.record(t,
		"watch port_ready loopback denied",
		err,
		policycode.SandboxTryLoopbackConnect.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/watch.validateLoopbackAuthority", Target: rejectCarrier, Branch: "case \"port_ready\""},
	)

	_, err = watchReg.Run(ctx, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}},
	}, tools.ToolContext{})
	witnesses.record(t,
		"watch http_ready loopback denied",
		err,
		policycode.SandboxTryLoopbackConnect.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/watch.validateLoopbackAuthority", Target: rejectCarrier, Branch: "case \"http_ready\""},
	)

	_, err = httpaction.Perform(
		ctx,
		httpaction.Deps{},
		map[string]any{"url": "http://127.0.0.1:8080/api"},
		tools.ToolContext{
			Local:  tools.InvocationLocal{SocksProxyEnv: true},
			Direct: tools.InvocationDirect{DirectIPRequested: true},
		},
		httpaction.ExchangeOptions{},
	)
	witnesses.record(t,
		"httpaction socks_proxy incompatible with direct_ip",
		err,
		policycode.SandboxSocksProxyInvalid.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.SocksProxyEnv",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/httpaction.loopbackPolicy", Target: rejectCarrier},
	)

	captureHandler := page.CaptureHandler(nil, nil, nil)
	_, err = captureHandler(ctx, map[string]any{"url": "http://127.0.0.1:8080/"}, tools.ToolContext{})
	witnesses.record(t,
		"page capture loopback denied",
		err,
		policycode.SandboxTryLoopbackConnect.String(),
		"param github.com/lycaon/lycaon/internal/tools/native/page.requireLoopbackAuthority.rawURL",
	)

	cmdContract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command tool contract missing")
	}
	projectRoot := t.TempDir()
	outsideDir := t.TempDir()
	outsideRead := filepath.Join(outsideDir, "outside-read.txt")
	outsideWrite := filepath.Join(outsideDir, "outside-write.txt")
	baseTC := tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "batch4-chat", ToolCallID: "call-batch4"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectRoot, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}

	execNoGate := toolexecution.NewExecutor(nil, nil, "implement")
	_, err = execNoGate.Boundary.ReviewRedirectRead(ctx, baseTC, tools.RedirectRead{Operator: "<", Path: outsideRead, Closed: true})
	witnesses.record(t,
		"redirect read without approval gate",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Approvals.approvalGate",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewOutsideRead"), Target: rejectCarrier},
	)

	askReg := tools.NewDefaultRegistry()
	if err := askReg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		t.Fatal("a command that needs approval ran on a host that cannot ask")
		return "", nil
	}); err != nil {
		t.Fatalf("register command: %v", err)
	}
	execNoCheckpoints := toolexecution.NewExecutor(batch4AskPolicy{}, askReg, "implement")
	_, err = execNoCheckpoints.Invoke(ctx, "command", map[string]any{"command": "ls"}, baseTC)
	witnesses.record(t,
		"approval required without checkpoints",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Approvals.checkpointMgr",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Executor)(nil), "applyPreInvokePolicy"), Target: rejectCarrier},
	)

	execGateDeny := toolexecution.NewExecutor(nil, nil, "implement")
	execGateDeny.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{
		result: &hitl.ApprovalResult{
			Denied:      true,
			DenyCode:    policycode.ApprovalRuleDenied,
			DenySubject: outsideRead,
		},
	})
	t.Cleanup(func() { _ = execGateDeny.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execGateDeny.Boundary.ReviewRedirectRead(ctx, baseTC, tools.RedirectRead{Operator: "<", Path: outsideRead, Closed: true})
	witnesses.record(t,
		"redirect read denied by approval gate",
		err,
		policycode.ApprovalRuleDenied.String(),
		"field github.com/lycaon/lycaon/internal/hitl.ApprovalResult.Denied",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "evaluateOutsideFile"), Target: rejectCarrier},
	)

	execNoReadPreflight := toolexecution.NewExecutor(nil, nil, "implement")
	execNoReadPreflight.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execNoReadPreflight.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execNoReadPreflight.Boundary.ReviewRedirectRead(ctx, baseTC, tools.RedirectRead{Operator: "<", Path: outsideRead, Closed: true})
	witnesses.record(t,
		"redirect read without readPathPreflight",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Boundary.readPathPreflight",
	)

	execReadDeclined := toolexecution.NewExecutor(nil, nil, "implement")
	execReadDeclined.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execReadDeclined.Approvals.ReleaseEgressResolver(context.Background()) })
	execReadDeclined.Boundary.SetReadPathPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{
			Authorized:  false,
			DenialCause: isolation.PathDenialUserDeclined,
		}, nil
	})
	_, err = execReadDeclined.Boundary.ReviewRedirectRead(ctx, baseTC, tools.RedirectRead{Operator: "<", Path: outsideRead, Closed: true})
	witnesses.record(t,
		"redirect read preflight declined by user",
		err,
		policycode.SandboxReadPathDenied.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
	)

	execReadDefaultUnavailable := toolexecution.NewExecutor(nil, nil, "implement")
	execReadDefaultUnavailable.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execReadDefaultUnavailable.Approvals.ReleaseEgressResolver(context.Background()) })
	execReadDefaultUnavailable.Boundary.SetReadPathPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{Authorized: false}, nil
	})
	_, err = execReadDefaultUnavailable.Boundary.ReviewRedirectRead(ctx, baseTC, tools.RedirectRead{Operator: "<", Path: outsideRead, Closed: true})
	witnesses.record(t,
		"redirect read preflight did not install authority",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.DenialCause",
		rejectinventory.Source{Function: executionPackage + ".pathPreflightReject", Target: rejectCarrier},
	)

	execReadNonHuman := toolexecution.NewExecutor(nil, nil, "implement")
	execReadNonHuman.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execReadNonHuman.Approvals.ReleaseEgressResolver(context.Background()) })
	execReadNonHuman.Boundary.SetReadPathPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{
			Authorized:         false,
			DenialCause:        isolation.PathDenialNonHumanRejected,
			ApprovalResolvedBy: authzledger.ResolvedByPolicy,
		}, nil
	})
	_, err = execReadNonHuman.Boundary.ReviewRedirectRead(ctx, baseTC, tools.RedirectRead{Operator: "<", Path: outsideRead, Closed: true})
	witnesses.record(t,
		"redirect read non-human policy refusal",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"param github.com/lycaon/lycaon/internal/toolexecution.approvalRefusalReject.cause",
	)

	outsideWriteSubject := pathgrant.Subject{Path: outsideWrite, Access: pathgrant.AccessWrite}
	execOutputDeclined := toolexecution.NewExecutor(nil, nil, "implement")
	execOutputDeclined.Approvals.SetCheckpointManager(ctx,
		batch6StubCheckpointManager{final: &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman}},
		batch6StubApprovalGate{result: &hitl.ApprovalResult{Decision: &gate.Decision{Primary: api.GateOutsideRootsWrite}}},
	)
	t.Cleanup(func() { _ = execOutputDeclined.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execOutputDeclined.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-0", ">", outsideWriteSubject)
	witnesses.record(t,
		"redirect write declined by user",
		err,
		policycode.SandboxWriteRootDenied.String(),
		rejectinventory.DecisionIdentity(hitl.CheckpointAuthorizes),
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewOutsideOutput"), Target: executionPackage + ".reviewedAccessReject"},
	)

	execNoWritePreflight := toolexecution.NewExecutor(nil, nil, "implement")
	_, err = execNoWritePreflight.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-1", ">", outsideWriteSubject)
	witnesses.record(t,
		"redirect write root without writeRootPreflight",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Boundary.writeRootPreflight",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewWriteRoot"), Target: rejectCarrier},
	)

	execWriteDeclined := toolexecution.NewExecutor(nil, nil, "implement")
	execWriteDeclined.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{
			Authorized:  false,
			DenialCause: isolation.PathDenialUserDeclined,
		}, nil
	})
	_, err = execWriteDeclined.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-2", ">", outsideWriteSubject)
	witnesses.record(t,
		"redirect write root preflight declined by user",
		err,
		policycode.SandboxWriteRootDenied.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewWriteRoot"), Target: executionPackage + ".pathPreflightReject"},
	)

	for _, denial := range []struct {
		cause    isolation.PathDenialCause
		code     string
		function string
	}{
		{isolation.PathDenialApprovalRule, policycode.ApprovalRuleDenied.String(), "approvalRuleDeniedReject"},
		{isolation.PathDenialControlPlanePolicy, policycode.SandboxControlPlaneDenied.String(), "pathPreflightReject"},
		{isolation.PathDenialPathTooLong, policycode.SandboxPathTooLong.String(), "pathPreflightReject"},
		{"", policycode.SandboxApprovalUnavailable.String(), "pathPreflightReject"},
	} {
		exec := toolexecution.NewExecutor(nil, nil, "implement")
		exec.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
			return toolexecution.PathPreflightResult{DenialCause: denial.cause}, nil
		})
		_, err := exec.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-denied", ">", outsideWriteSubject)
		witnesses.record(t, "redirect root "+string(denial.cause), err, denial.code,
			"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.DenialCause",
			rejectinventory.Source{Function: executionPackage + "." + denial.function, Target: rejectCarrier})
	}

	resolvedProjectRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	pubTC := baseTC
	pubTC.Identity.Agent = toolprofiles.DefaultToolProfileID
	pubTC.Source.Roots = []projectroot.RootRef{{ID: "root", Label: "root", Path: resolvedProjectRoot, IsPrimary: true}}
	pubBoundary := sandbox.NewBoundary(
		sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"read": true, "write": true}}},
	)
	progPaths, err := projectpaths.NewProgramPaths(ctx, pubBoundary, pubTC, "")
	if err != nil {
		t.Fatalf("NewProgramPaths: %v", err)
	}
	pub := &mutation.Publication{Program: mutation.Program{Paths: progPaths}, Tools: pubTC}
	longPath := pathgrant.Canonical(outsideDir)
	for len(longPath) <= pathgrant.MaxCanonicalPathBytes {
		longPath = filepath.Join(longPath, strings.Repeat("a", 100))
	}
	_, err = pub.Open(ctx, commandprogram.OutputDestination{
		Redirect: commandsurface.ProgramRedirect{Operator: ">"},
		Target:   commandprogram.Field{Value: longPath},
	})
	witnesses.record(t, "output redirect path too long", err, policycode.SandboxPathTooLong.String(),
		"github.com/lycaon/lycaon/internal/pathgrant.IsPathTooLong",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*mutation.Publication)(nil), "bindOutput"), Target: rejectCarrier})
	_, err = pub.OpenInput(ctx, commandprogram.InputDestination{
		Redirect: commandsurface.ProgramRedirect{Operator: "<"},
		Target:   commandprogram.Field{Value: longPath},
	})
	witnesses.record(t, "input redirect path too long", err, policycode.SandboxPathTooLong.String(),
		"github.com/lycaon/lycaon/internal/pathgrant.IsPathTooLong",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*mutation.Publication)(nil), "bindInput"), Target: rejectCarrier})

	return witnesses
}

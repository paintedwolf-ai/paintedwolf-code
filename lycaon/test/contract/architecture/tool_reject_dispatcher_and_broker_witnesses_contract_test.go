package contract

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type batch4StubApprovalGate struct {
	hitl.ApprovalGate
	result *hitl.ApprovalResult
}

func (g batch4StubApprovalGate) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	return g.result, nil
}

func collectBatch4AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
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

	// 1. internal/watch/tools.go (2 sites: port_ready & http_ready loopback authority).
	watchReg := tools.NewDefaultRegistry()
	if err := watch.RegisterWatchTools(watchReg, watch.ToolDeps{}); err != nil {
		t.Fatalf("RegisterWatchTools: %v", err)
	}
	_, err := watchReg.Run(ctx, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "port_ready", "port": float64(8080)}},
	}, tools.ToolContext{})
	recordReject(
		"watch port_ready loopback denied",
		err,
		isolation.CodeTryLoopbackConnect,
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/watch.validateLoopbackAuthority", Target: rejectCarrier, Branch: "case \"port_ready\""},
	)

	_, err = watchReg.Run(ctx, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}},
	}, tools.ToolContext{})
	recordReject(
		"watch http_ready loopback denied",
		err,
		isolation.CodeTryLoopbackConnect,
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/watch.validateLoopbackAuthority", Target: rejectCarrier, Branch: "case \"http_ready\""},
	)

	// 2. internal/httpaction/tool.go (1 site: socks_proxy + direct_ip conflict).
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
	recordReject(
		"httpaction socks_proxy incompatible with direct_ip",
		err,
		isolation.CodeSocksProxyInvalid,
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.SocksProxyEnv",
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/httpaction.loopbackPolicy", Target: rejectCarrier},
	)

	// 3. internal/tools/native/page/loopback_authority.go (1 site: page capture loopback authority).
	captureHandler := page.CaptureHandler(nil, nil, nil)
	_, err = captureHandler(ctx, map[string]any{"url": "http://127.0.0.1:8080/"}, tools.ToolContext{})
	recordReject(
		"page capture loopback denied",
		err,
		isolation.CodeTryLoopbackConnect,
		"param github.com/lycaon/lycaon/internal/tools/native/page.requireLoopbackAuthority.rawURL",
	)

	// 4. internal/toolexecution/{read_path_capability,write_root_capability,approval_refusal}.go (8 sites).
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

	// 4a. read_path_capability.go:67 — approvalGate == nil -> SANDBOX_APPROVAL_UNAVAILABLE.
	execNoGate := toolexecution.NewExecutor(nil, nil, "implement")
	_, err = execNoGate.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read without approval gate",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/toolexecution.Approvals.approvalGate",
	)

	// 4b. read_path_capability.go:105 — approvalGate denies -> APPROVAL_RULE_DENIED.
	execGateDeny := toolexecution.NewExecutor(nil, nil, "implement")
	execGateDeny.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{
		result: &hitl.ApprovalResult{
			Denied:      true,
			DenyCode:    hitl.CodeApprovalRuleDenied,
			DenySubject: outsideRead,
		},
	})
	t.Cleanup(func() { _ = execGateDeny.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execGateDeny.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read denied by approval gate",
		err,
		hitl.CodeApprovalRuleDenied,
		"field github.com/lycaon/lycaon/internal/hitl.ApprovalResult.Denied",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewOutsideRead"), Target: rejectCarrier},
	)

	// 4c. read_path_capability.go:117 — readPathPreflight == nil -> SANDBOX_APPROVAL_UNAVAILABLE.
	execNoReadPreflight := toolexecution.NewExecutor(nil, nil, "implement")
	execNoReadPreflight.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execNoReadPreflight.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execNoReadPreflight.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read without readPathPreflight",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/toolexecution.Boundary.readPathPreflight",
	)

	// 4d. read_path_capability.go:128 — readPathPreflight user-declined -> SANDBOX_READ_PATH_DENIED.
	execReadDeclined := toolexecution.NewExecutor(nil, nil, "implement")
	execReadDeclined.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execReadDeclined.Approvals.ReleaseEgressResolver(context.Background()) })
	execReadDeclined.Boundary.SetReadPathPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{
			Authorized:  false,
			DenialCause: isolation.PathDenialUserDeclined,
		}, nil
	})
	_, err = execReadDeclined.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read preflight declined by user",
		err,
		isolation.CodeReadPathDenied,
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
	)

	// 4e. write_root_capability.go:124 — pathPreflightReject default branch -> SANDBOX_APPROVAL_UNAVAILABLE.
	execReadDefaultUnavailable := toolexecution.NewExecutor(nil, nil, "implement")
	execReadDefaultUnavailable.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execReadDefaultUnavailable.Approvals.ReleaseEgressResolver(context.Background()) })
	execReadDefaultUnavailable.Boundary.SetReadPathPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{Authorized: false}, nil
	})
	_, err = execReadDefaultUnavailable.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read preflight did not install authority",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
	)

	// 4f. approval_refusal.go:31 — non-human rejection -> SANDBOX_APPROVAL_UNAVAILABLE.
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
	_, err = execReadNonHuman.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read non-human policy refusal",
		err,
		isolation.CodeApprovalUnavailable,
		"param github.com/lycaon/lycaon/internal/toolexecution.approvalRefusalReject.cause",
	)

	// 4g. write_root_capability.go:73 — writeRootPreflight == nil -> SANDBOX_APPROVAL_UNAVAILABLE.
	execNoWritePreflight := toolexecution.NewExecutor(nil, nil, "implement")
	_, err = execNoWritePreflight.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-1", ">", outsideWrite, outsideDir)
	recordReject(
		"redirect write root without writeRootPreflight",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/toolexecution.Boundary.writeRootPreflight",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewWriteRoot"), Target: rejectCarrier},
	)

	// 4h. write_root_capability.go:84 — writeRootPreflight user-declined -> SANDBOX_WRITE_ROOT_DENIED.
	execWriteDeclined := toolexecution.NewExecutor(nil, nil, "implement")
	execWriteDeclined.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{
			Authorized:  false,
			DenialCause: isolation.PathDenialUserDeclined,
		}, nil
	})
	_, err = execWriteDeclined.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-2", ">", outsideWrite, outsideDir)
	recordReject(
		"redirect write root preflight declined by user",
		err,
		isolation.CodeWriteRootDenied,
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Boundary)(nil), "reviewWriteRoot"), Target: executionPackage + ".pathPreflightReject"},
	)

	for _, denial := range []struct {
		cause    isolation.PathDenialCause
		code     string
		function string
	}{
		{isolation.PathDenialApprovalRule, hitl.CodeApprovalRuleDenied, "approvalRuleDeniedReject"},
		{isolation.PathDenialControlPlanePolicy, isolation.CodeControlPlaneDenied, "pathPreflightReject"},
		{"", isolation.CodeApprovalUnavailable, "pathPreflightReject"},
	} {
		exec := toolexecution.NewExecutor(nil, nil, "implement")
		exec.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
			return toolexecution.PathPreflightResult{DenialCause: denial.cause}, nil
		})
		_, err := exec.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-denied", ">", outsideWrite, outsideDir)
		recordReject("redirect root "+string(denial.cause), err, denial.code,
			"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.DenialCause",
			rejectinventory.Source{Function: executionPackage + "." + denial.function, Target: rejectCarrier})
	}

	return witnesses
}

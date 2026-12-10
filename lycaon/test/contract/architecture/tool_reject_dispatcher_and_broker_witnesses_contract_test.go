package contract

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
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

// batch4AuthorityScope identifies the runtime tool-owner and redirect/path
// approval-broker structured refusal sites enforced by this suite (12 sites,
// strictly disjoint from PRs #3122, #3129, and #3130).
func batch4AuthorityScope(site rejectinventory.Site) bool {
	switch site.Rel {
	case "internal/watch/tools.go",
		"internal/httpaction/tool.go",
		"internal/tools/native/page/loopback_authority.go",
		"internal/toolexecution/read_path_capability.go",
		"internal/toolexecution/approval_refusal.go":
		return true
	case "internal/toolexecution/write_root_capability.go":
		return site.Line == 107 || site.Line == 118 || site.Line == 164
	default:
		return false
	}
}

func collectBatch4AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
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
		policycode.SandboxTryLoopbackConnect.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
	)

	_, err = watchReg.Run(ctx, "watch", map[string]any{
		"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}},
	}, tools.ToolContext{})
	recordReject(
		"watch http_ready loopback denied",
		err,
		policycode.SandboxTryLoopbackConnect.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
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
		policycode.SandboxSocksProxyInvalid.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.SocksProxyEnv",
	)

	// 3. internal/tools/native/page/loopback_authority.go (1 site: page capture loopback authority).
	captureHandler := page.CaptureHandler(nil, nil, nil)
	_, err = captureHandler(ctx, map[string]any{"url": "http://127.0.0.1:8080/"}, tools.ToolContext{})
	recordReject(
		"page capture loopback denied",
		err,
		policycode.SandboxTryLoopbackConnect.String(),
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
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Approvals.approvalGate",
	)

	// 4b. read_path_capability.go:105 — approvalGate denies -> APPROVAL_RULE_DENIED.
	execGateDeny := toolexecution.NewExecutor(nil, nil, "implement")
	execGateDeny.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{
		result: &hitl.ApprovalResult{
			Denied:      true,
			DenyCode:    policycode.ApprovalRuleDenied,
			DenySubject: outsideRead,
		},
	})
	t.Cleanup(func() { _ = execGateDeny.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execGateDeny.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read denied by approval gate",
		err,
		policycode.ApprovalRuleDenied.String(),
		"field github.com/lycaon/lycaon/internal/hitl.ApprovalResult.Denied",
	)

	// 4c. read_path_capability.go:117 — readPathPreflight == nil -> SANDBOX_APPROVAL_UNAVAILABLE.
	execNoReadPreflight := toolexecution.NewExecutor(nil, nil, "implement")
	execNoReadPreflight.Approvals.SetCheckpointManager(ctx, nil, batch4StubApprovalGate{result: &hitl.ApprovalResult{}})
	t.Cleanup(func() { _ = execNoReadPreflight.Approvals.ReleaseEgressResolver(context.Background()) })
	_, err = execNoReadPreflight.Boundary.ReviewRedirectRead(ctx, baseTC, "<", outsideRead)
	recordReject(
		"redirect read without readPathPreflight",
		err,
		policycode.SandboxApprovalUnavailable.String(),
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
		policycode.SandboxReadPathDenied.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
	)

	// 4e. write_root_capability.go:163 — pathPreflightReject default branch -> SANDBOX_APPROVAL_UNAVAILABLE.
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
		policycode.SandboxApprovalUnavailable.String(),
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
		policycode.SandboxApprovalUnavailable.String(),
		"param github.com/lycaon/lycaon/internal/toolexecution.approvalRefusalReject.cause",
	)

	// 4g. write_root_capability.go:106 — writeRootPreflight == nil -> SANDBOX_APPROVAL_UNAVAILABLE.
	outsideWriteSubject := pathgrant.Subject{Path: outsideWrite, Access: pathgrant.AccessWrite}
	execNoWritePreflight := toolexecution.NewExecutor(nil, nil, "implement")
	_, err = execNoWritePreflight.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-1", ">", outsideWriteSubject)
	recordReject(
		"redirect write root without writeRootPreflight",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Boundary.writeRootPreflight",
	)

	// 4h. write_root_capability.go:117 — writeRootPreflight user-declined -> SANDBOX_WRITE_ROOT_DENIED.
	execWriteDeclined := toolexecution.NewExecutor(nil, nil, "implement")
	execWriteDeclined.Boundary.SetWriteRootPreflight(func(context.Context, string, map[string]any, tools.ToolContext, string) (toolexecution.PathPreflightResult, error) {
		return toolexecution.PathPreflightResult{
			Authorized:  false,
			DenialCause: isolation.PathDenialUserDeclined,
		}, nil
	})
	_, err = execWriteDeclined.Boundary.ReviewRedirectRoot(ctx, baseTC, "exec-2", ">", outsideWriteSubject)
	recordReject(
		"redirect write root preflight declined by user",
		err,
		policycode.SandboxWriteRootDenied.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.PathPreflightResult.Authorized",
	)

	return witnesses
}

// TestBatch4AuthorityRefusalSitesHaveExecutableWitnesses enforces real
// production occurrence witnesses across watch, httpaction, page loopback, and
// redirect/path approval-broker refusal sites.
func TestBatch4AuthorityRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	inv := scanToolRejectEmission(t)
	scoped := 0
	for _, site := range inv.Sites {
		if site.Authority && batch4AuthorityScope(site) {
			scoped++
		}
	}
	if scoped != 12 {
		t.Fatalf("expected 12 batch-4 authority refusal sites, found %d", scoped)
	}

	witnesses := collectBatch4AuthorityWitnesses(t)
	unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch4AuthorityScope, witnesses)
	if len(unwitnessed) > 0 {
		for _, finding := range unwitnessed {
			t.Errorf("unwitnessed batch-4 authority refusal site: %s", finding)
		}
	}
}

// TestBatch4AuthorityRefusalWitnessGateDetectsUnwitnessedSite is the negative
// control proving that dropping any required witness fails the gate and names
// the exact unwitnessed file and refusal code.
func TestBatch4AuthorityRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	inv := scanToolRejectEmission(t)
	witnesses := collectBatch4AuthorityWitnesses(t)

	for _, drop := range []struct {
		name     string
		code     string
		decision string
		wantFile string
	}{
		{
			name:     "drop httpaction socks_proxy witness",
			code:     policycode.SandboxSocksProxyInvalid.String(),
			decision: "field github.com/lycaon/lycaon/internal/tools.InvocationLocal.SocksProxyEnv",
			wantFile: "internal/httpaction/tool.go",
		},
		{
			name:     "drop write_root_capability writeRootPreflight witness",
			code:     policycode.SandboxApprovalUnavailable.String(),
			decision: "field github.com/lycaon/lycaon/internal/toolexecution.Boundary.writeRootPreflight",
			wantFile: "internal/toolexecution/write_root_capability.go",
		},
	} {
		t.Run(drop.name, func(t *testing.T) {
			reduced := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
				return w.Code == drop.code && w.Decision == drop.decision
			})
			unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch4AuthorityScope, reduced)
			if len(unwitnessed) != 1 {
				t.Fatalf("dropping (%s, %s) produced %d findings, want 1: %v", drop.code, drop.decision, len(unwitnessed), unwitnessed)
			}
			if unwitnessed[0].Site.Rel != drop.wantFile {
				t.Fatalf("expected finding for %s, got %s", drop.wantFile, unwitnessed[0])
			}
		})
	}
}

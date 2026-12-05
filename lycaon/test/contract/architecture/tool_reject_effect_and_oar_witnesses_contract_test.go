package architecture_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/test/contract/architecture/rejectinventory"
)

type batch5StubLocalListenGate struct {
	result tools.LocalListenResult
}

func (g batch5StubLocalListenGate) Await(context.Context, tools.LocalListenAsk) (tools.LocalListenResult, error) {
	return g.result, nil
}

func (g batch5StubLocalListenGate) SessionListenGrant(context.Context, string, string) (bool, []uint16) {
	return false, nil
}

type batch5StubLoopbackConnectGate struct {
	result tools.LoopbackConnectResult
}

func (g batch5StubLoopbackConnectGate) Await(context.Context, tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error) {
	return g.result, nil
}

func (g batch5StubLoopbackConnectGate) SessionLoopbackGrant(context.Context, string, string) (bool, []uint16) {
	return false, nil
}

type batch5StubLocalNetworkGate struct {
	result tools.LocalNetworkResult
}

func (g batch5StubLocalNetworkGate) AwaitCombined(context.Context, tools.LocalNetworkAsk) (tools.LocalNetworkResult, error) {
	return g.result, nil
}

// batch5AuthorityScope identifies the 2 remaining effect-time package-boundary
// sites plus the 8 local-listen / loopback-connect / combined local-network
// approval-broker sites (10 sites, strictly disjoint from PRs #3122, #3129,
// #3130, and #3134).
func batch5AuthorityScope(site rejectinventory.Site) bool {
	switch site.Rel {
	case "internal/toolexecution/package_execution_boundary.go",
		"internal/toolexecution/local_listen_capability.go",
		"internal/toolexecution/loopback_connect_capability.go",
		"internal/toolexecution/local_network_capability.go":
		return true
	default:
		return false
	}
}

func newBatch5Executor(t *testing.T) *toolexecution.Executor {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	for _, name := range []string{"command", "terminal_send"} {
		if err := reg.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			t.Fatalf("unexpected tool dispatch for %s: expected pre-invoke refusal", name)
			return "", nil
		}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	return toolexecution.NewExecutor(nil, reg, "implement")
}

func collectBatch5AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var witnesses []rejectinventory.Witness
	recordReject := func(name string, err error, wantCode, decision string) {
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
		})
	}

	ctx := t.Context()
	projectRoot := t.TempDir()
	cmdContract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command tool contract missing")
	}
	termSendContract, ok := toolcontract.Lookup("terminal_send")
	if !ok {
		t.Fatal("terminal_send tool contract missing")
	}

	baseCmdTC := tools.ToolContext{
		Invocation: tools.Invocation{Contract: cmdContract},
		Identity:   tools.InvocationIdentity{SessionID: "batch5-chat", ToolCallID: "call-batch5"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "root", Path: projectRoot, IsPrimary: true}},
			ActiveRootID: "root",
		},
	}

	// 1. internal/toolexecution/package_execution_boundary.go:37 — held terminal package execution.
	execPkgTerm := newBatch5Executor(t)
	termTC := baseCmdTC
	termTC.Invocation.Contract = termSendContract
	_, err := execPkgTerm.Invoke(ctx, "terminal_send", map[string]any{
		"input": "npx create-vite app{Enter}",
	}, termTC)
	recordReject(
		"terminal_send package execution requires fresh boundary",
		err,
		isolation.CodeRemotePackageRequiresFreshBoundary,
		"(*github.com/lycaon/lycaon/internal/packageexec.Service).ClassifyTerminalInput",
	)

	// 2. internal/toolexecution/package_execution_boundary.go:93 — package boundary widening via socks_proxy.
	execPkgWiden := newBatch5Executor(t)
	pkgWidenTC := baseCmdTC
	pkgWidenTC.Local.SocksProxyEnv = true
	_, err = execPkgWiden.Invoke(ctx, "command", map[string]any{
		"command": "npm install",
	}, pkgWidenTC)
	recordReject(
		"package execution refuses widening with socks_proxy",
		err,
		isolation.CodeRemotePackageCapabilityDenied,
		"field github.com/lycaon/lycaon/internal/tools.InvocationFiles.PackageExecution",
	)

	listenArgs := map[string]any{
		"command": "echo listen",
		"capability_request": map[string]any{
			"local_listen": map[string]any{"ports": []any{float64(8080)}},
		},
	}

	// 3. internal/toolexecution/local_listen_capability.go:50 — localListenGate == nil.
	execNoListenGate := newBatch5Executor(t)
	_, err = execNoListenGate.Invoke(ctx, "command", listenArgs, baseCmdTC)
	recordReject(
		"local_listen without approval gate",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/toolexecution.Capabilities.localListenGate",
	)

	// 4. internal/toolexecution/local_listen_capability.go:75 — localListenGate denied.
	execListenDenied := newBatch5Executor(t)
	execListenDenied.Capabilities.SetLocalListenGate(batch5StubLocalListenGate{
		result: tools.LocalListenResult{
			Denied:      true,
			DenialCause: isolation.PathDenialUserDeclined,
		},
	})
	_, err = execListenDenied.Invoke(ctx, "command", listenArgs, baseCmdTC)
	recordReject(
		"local_listen denied by user",
		err,
		isolation.CodeLocalListenDenied,
		"field github.com/lycaon/lycaon/internal/tools.LocalListenResult.Denied",
	)

	// 5. internal/toolexecution/local_listen_capability.go:78 — localListenGate expired/unauthorized.
	execListenExpired := newBatch5Executor(t)
	execListenExpired.Capabilities.SetLocalListenGate(batch5StubLocalListenGate{
		result: tools.LocalListenResult{Authorized: false},
	})
	_, err = execListenExpired.Invoke(ctx, "command", listenArgs, baseCmdTC)
	recordReject(
		"local_listen unauthorized/expired",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/tools.LocalListenResult.Authorized",
	)

	connectArgs := map[string]any{
		"command": "echo connect",
		"capability_request": map[string]any{
			"loopback_connect": map[string]any{"ports": []any{float64(8080)}},
		},
	}

	// 6. internal/toolexecution/loopback_connect_capability.go:81 — loopbackConnectGate == nil.
	execNoConnectGate := newBatch5Executor(t)
	_, err = execNoConnectGate.Invoke(ctx, "command", connectArgs, baseCmdTC)
	recordReject(
		"loopback_connect without approval gate",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/toolexecution.Capabilities.loopbackConnectGate",
	)

	// 7. internal/toolexecution/loopback_connect_capability.go:102 — loopbackConnectGate denied.
	execConnectDenied := newBatch5Executor(t)
	execConnectDenied.Capabilities.SetLoopbackConnectGate(batch5StubLoopbackConnectGate{
		result: tools.LoopbackConnectResult{
			Denied:      true,
			DenialCause: isolation.PathDenialUserDeclined,
		},
	})
	_, err = execConnectDenied.Invoke(ctx, "command", connectArgs, baseCmdTC)
	recordReject(
		"loopback_connect denied by user",
		err,
		isolation.CodeLoopbackConnectDenied,
		"field github.com/lycaon/lycaon/internal/tools.LoopbackConnectResult.Denied",
	)

	// 8. internal/toolexecution/loopback_connect_capability.go:105 — loopbackConnectGate expired/unauthorized.
	execConnectExpired := newBatch5Executor(t)
	execConnectExpired.Capabilities.SetLoopbackConnectGate(batch5StubLoopbackConnectGate{
		result: tools.LoopbackConnectResult{Authorized: false},
	})
	_, err = execConnectExpired.Invoke(ctx, "command", connectArgs, baseCmdTC)
	recordReject(
		"loopback_connect unauthorized/expired",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/tools.LoopbackConnectResult.Authorized",
	)

	combinedArgs := map[string]any{
		"command": "echo combined",
		"capability_request": map[string]any{
			"local_listen":     map[string]any{"ports": []any{float64(8080)}},
			"loopback_connect": map[string]any{"ports": []any{float64(8081)}},
		},
	}

	// 9. internal/toolexecution/local_network_capability.go:65 — combined localNetworkGate denied.
	execNetDenied := newBatch5Executor(t)
	execNetDenied.Capabilities.SetLocalNetworkGate(batch5StubLocalNetworkGate{
		result: tools.LocalNetworkResult{
			Denied:      true,
			DenialCause: isolation.PathDenialUserDeclined,
		},
	})
	_, err = execNetDenied.Invoke(ctx, "command", combinedArgs, baseCmdTC)
	recordReject(
		"combined local_network denied by user",
		err,
		isolation.CodeLocalNetworkDenied,
		"field github.com/lycaon/lycaon/internal/tools.LocalNetworkResult.Denied",
	)

	// 10. internal/toolexecution/local_network_capability.go:68 — combined localNetworkGate expired/unauthorized.
	execNetExpired := newBatch5Executor(t)
	execNetExpired.Capabilities.SetLocalNetworkGate(batch5StubLocalNetworkGate{
		result: tools.LocalNetworkResult{Authorized: false},
	})
	_, err = execNetExpired.Invoke(ctx, "command", combinedArgs, baseCmdTC)
	recordReject(
		"combined local_network unauthorized/expired",
		err,
		isolation.CodeApprovalUnavailable,
		"field github.com/lycaon/lycaon/internal/tools.LocalNetworkResult.Authorized",
	)

	return witnesses
}

// TestBatch5EffectAndLocalNetworkRefusalSitesHaveExecutableWitnesses enforces
// real production occurrence witnesses for the 2 effect-time package-boundary
// sites and 8 local-network approval-broker sites.
func TestBatch5EffectAndLocalNetworkRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	t.Parallel()
	report, err := rejectinventory.Analyze(lycaonRoot(t))
	if err != nil {
		t.Fatalf("rejectinventory.Analyze: %v", err)
	}
	var scoped []rejectinventory.Site
	for _, site := range report.Sites {
		if batch5AuthorityScope(site) {
			scoped = append(scoped, site)
		}
	}
	if len(scoped) != 10 {
		t.Fatalf("expected 10 batch-5 authority refusal sites, found %d", len(scoped))
	}

	witnesses := collectBatch5AuthorityWitnesses(t)
	unwitnessed := rejectinventory.UnwitnessedDecisions(scoped, witnesses)
	if len(unwitnessed) > 0 {
		for _, finding := range unwitnessed {
			t.Errorf("unwitnessed batch-5 authority refusal site: %s", finding)
		}
	}
}

// TestBatch5EffectAndLocalNetworkRefusalWitnessGateDetectsUnwitnessedSite is
// the negative control proving that dropping any required witness fails the
// gate and names the exact unwitnessed file and refusal code.
func TestBatch5EffectAndLocalNetworkRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	t.Parallel()
	report, err := rejectinventory.Analyze(lycaonRoot(t))
	if err != nil {
		t.Fatalf("rejectinventory.Analyze: %v", err)
	}
	var scoped []rejectinventory.Site
	for _, site := range report.Sites {
		if batch5AuthorityScope(site) {
			scoped = append(scoped, site)
		}
	}
	witnesses := collectBatch5AuthorityWitnesses(t)

	for _, drop := range []struct {
		name     string
		code     string
		decision string
		wantFile string
	}{
		{
			name:     "drop package_execution_boundary ClassifyTerminalInput witness",
			code:     isolation.CodeRemotePackageRequiresFreshBoundary,
			decision: "(*github.com/lycaon/lycaon/internal/packageexec.Service).ClassifyTerminalInput",
			wantFile: "internal/toolexecution/package_execution_boundary.go",
		},
		{
			name:     "drop local_network_capability Denied witness",
			code:     isolation.CodeLocalNetworkDenied,
			decision: "field github.com/lycaon/lycaon/internal/tools.LocalNetworkResult.Denied",
			wantFile: "internal/toolexecution/local_network_capability.go",
		},
	} {
		t.Run(drop.name, func(t *testing.T) {
			reduced := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
				return w.Code == drop.code && w.Decision == drop.decision
			})
			unwitnessed := rejectinventory.UnwitnessedDecisions(scoped, reduced)
			if len(unwitnessed) != 1 {
				t.Fatalf("dropping (%s, %s) produced %d findings, want 1: %v", drop.code, drop.decision, len(unwitnessed), unwitnessed)
			}
			if !strings.Contains(unwitnessed[0], drop.wantFile) {
				t.Fatalf("expected finding for %s, got %s", drop.wantFile, unwitnessed[0])
			}
		})
	}
}

package contract

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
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
	var witnesses refusalWitnesses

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

	execPkgTerm := newBatch5Executor(t)
	termTC := baseCmdTC
	termTC.Invocation.Contract = termSendContract
	_, err := execPkgTerm.Invoke(ctx, "terminal_send", map[string]any{
		"input": "npx create-vite app{Enter}",
	}, termTC)
	witnesses.record(t,
		"terminal_send package execution requires fresh boundary",
		err,
		policycode.RemotePackageExecutionRequiresFreshBoundary.String(),
		"(*github.com/lycaon/lycaon/internal/packageexec.Service).ClassifyTerminalInput",
	)

	execPkgWiden := newBatch5Executor(t)
	pkgWidenTC := baseCmdTC
	pkgWidenTC.Local.SocksProxyEnv = true
	_, err = execPkgWiden.Invoke(ctx, "command", map[string]any{
		"command": "npx create-vite app",
	}, pkgWidenTC)
	witnesses.record(t,
		"package execution refuses widening with socks_proxy",
		err,
		policycode.RemotePackageExecutionCapabilityDenied.String(),
		"field github.com/lycaon/lycaon/internal/tools.InvocationFiles.PackageExecution",
	)

	privateRoot := t.TempDir()
	testutil.FailErr(t, "name a private registry", os.WriteFile(filepath.Join(privateRoot, ".npmrc"), []byte("registry=https://packages.example.test/\n"), 0o600))
	execPkgRegistry := newBatch5Executor(t)
	pkgRegistryTC := baseCmdTC
	pkgRegistryTC.Source.Roots = []projectroot.RootRef{{ID: "root", Path: privateRoot, IsPrimary: true}}
	_, err = execPkgRegistry.Invoke(ctx, "command", map[string]any{
		"command": "npx report-tool",
	}, pkgRegistryTC)
	witnesses.record(t,
		"package execution refuses a registry the command does not name",
		err,
		policycode.RemotePackageRegistryNotSettled.String(),
		"field github.com/lycaon/lycaon/internal/packageexec.Execution.RegistryRefusal",
	)

	listenArgs := map[string]any{
		"command": "echo listen",
		"capability_request": map[string]any{
			"local_listen": map[string]any{"ports": []any{float64(8080)}},
		},
	}

	execNoListenGate := newBatch5Executor(t)
	_, err = execNoListenGate.Invoke(ctx, "command", listenArgs, baseCmdTC)
	witnesses.record(t,
		"local_listen without approval gate",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Capabilities.localListenGate",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "preflightLocalListenCapability"), Target: rejectCarrier, Branch: "if =="},
	)

	execListenDenied := newBatch5Executor(t)
	execListenDenied.Capabilities.SetLocalListenGate(batch5StubLocalListenGate{
		result: tools.LocalListenResult{
			Denied:      true,
			DenialCause: isolation.PathDenialUserDeclined,
		},
	})
	_, err = execListenDenied.Invoke(ctx, "command", listenArgs, baseCmdTC)
	witnesses.record(t,
		"local_listen denied by user",
		err,
		policycode.SandboxLocalListenDenied.String(),
		"field github.com/lycaon/lycaon/internal/tools.LocalListenResult.Denied",
	)

	execListenExpired := newBatch5Executor(t)
	execListenExpired.Capabilities.SetLocalListenGate(batch5StubLocalListenGate{
		result: tools.LocalListenResult{Authorized: false},
	})
	_, err = execListenExpired.Invoke(ctx, "command", listenArgs, baseCmdTC)
	witnesses.record(t,
		"local_listen unauthorized/expired",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/tools.LocalListenResult.Authorized",
	)

	connectArgs := map[string]any{
		"command": "echo connect",
		"capability_request": map[string]any{
			"loopback_connect": map[string]any{"ports": []any{float64(8080)}},
		},
	}

	execNoConnectGate := newBatch5Executor(t)
	_, err = execNoConnectGate.Invoke(ctx, "command", connectArgs, baseCmdTC)
	witnesses.record(t,
		"loopback_connect without approval gate",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/toolexecution.Capabilities.loopbackConnectGate",
		rejectinventory.Source{Function: rejectinventory.MethodIdentity((*toolexecution.Capabilities)(nil), "reviewLoopbackPorts"), Target: rejectCarrier, Branch: "if =="},
	)

	execConnectDenied := newBatch5Executor(t)
	execConnectDenied.Capabilities.SetLoopbackConnectGate(batch5StubLoopbackConnectGate{
		result: tools.LoopbackConnectResult{
			Denied:      true,
			DenialCause: isolation.PathDenialUserDeclined,
		},
	})
	_, err = execConnectDenied.Invoke(ctx, "command", connectArgs, baseCmdTC)
	witnesses.record(t,
		"loopback_connect denied by user",
		err,
		policycode.SandboxLoopbackConnectDenied.String(),
		"field github.com/lycaon/lycaon/internal/tools.LoopbackConnectResult.Denied",
	)

	execConnectExpired := newBatch5Executor(t)
	execConnectExpired.Capabilities.SetLoopbackConnectGate(batch5StubLoopbackConnectGate{
		result: tools.LoopbackConnectResult{Authorized: false},
	})
	_, err = execConnectExpired.Invoke(ctx, "command", connectArgs, baseCmdTC)
	witnesses.record(t,
		"loopback_connect unauthorized/expired",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/tools.LoopbackConnectResult.Authorized",
	)

	combinedArgs := map[string]any{
		"command": "echo combined",
		"capability_request": map[string]any{
			"local_listen":     map[string]any{"ports": []any{float64(8080)}},
			"loopback_connect": map[string]any{"ports": []any{float64(8081)}},
		},
	}

	execNetDenied := newBatch5Executor(t)
	execNetDenied.Capabilities.SetLocalNetworkGate(batch5StubLocalNetworkGate{
		result: tools.LocalNetworkResult{
			Denied:      true,
			DenialCause: isolation.PathDenialUserDeclined,
		},
	})
	_, err = execNetDenied.Invoke(ctx, "command", combinedArgs, baseCmdTC)
	witnesses.record(t,
		"combined local_network denied by user",
		err,
		policycode.SandboxLocalNetworkDenied.String(),
		"field github.com/lycaon/lycaon/internal/tools.LocalNetworkResult.Denied",
	)

	execNetExpired := newBatch5Executor(t)
	execNetExpired.Capabilities.SetLocalNetworkGate(batch5StubLocalNetworkGate{
		result: tools.LocalNetworkResult{Authorized: false},
	})
	_, err = execNetExpired.Invoke(ctx, "command", combinedArgs, baseCmdTC)
	witnesses.record(t,
		"combined local_network unauthorized/expired",
		err,
		policycode.SandboxApprovalUnavailable.String(),
		"field github.com/lycaon/lycaon/internal/tools.LocalNetworkResult.Authorized",
	)

	return witnesses
}

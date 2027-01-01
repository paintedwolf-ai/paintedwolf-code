package contract

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
)

type stubSocketRuntime struct {
	allow bool
	err   error
}

func (s stubSocketRuntime) AppliedGrants(string) []confine.SocketGrant             { return nil }
func (s stubSocketRuntime) ReplacedSockets(string, []confine.SocketGrant) []string { return nil }
func (s stubSocketRuntime) AuthorizedGrants(string, hitl.EffectPermitIdentity, string, []confine.SocketGrant) []confine.SocketGrant {
	return nil
}
func (s stubSocketRuntime) GrantChat(string, confine.SocketGrant, string, string, string, *time.Time) bool {
	return false
}
func (s stubSocketRuntime) IssuePermit(string, hitl.EffectPermitIdentity, string, confine.SocketGrant) {
}
func (s stubSocketRuntime) ConsumePermit(hitl.EffectPermitIdentity, string, confine.SocketGrant) (bool, error) {
	return s.allow, s.err
}

func collectBatch3AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out []rejectinventory.Witness
	add := func(state, tool, decision, wantCode string, rej *toolrejection.ToolReject, sources ...rejectinventory.Source) {
		t.Helper()
		if rej == nil || rej.Code.String() != wantCode {
			t.Fatalf("%s: got %+v, want *ToolReject(%s)", state, rej, wantCode)
		}
		out = append(out, rejectinventory.Witness{
			Sources:   sources,
			Tool:      tool,
			Recipient: "coordinator",
			State:     state,
			Decision:  decision,
			Code:      rej.Code.String(),
		})
	}

	stateRoot := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	controlPlaneFile := filepath.Join(stateRoot, "fixture.txt")
	contractcheck.FailErr(t, "write isolated control-plane fixture", os.WriteFile(controlPlaneFile, []byte("fixture"), 0o600))

	add("confine_roots_control_plane_path", "command",
		"param github.com/lycaon/lycaon/internal/tools.writeRootRefusalReject.err",
		policycode.SandboxCapabilityRequestInvalid.String(),
		tools.ValidateAttachedRootsForAction([]string{controlPlaneFile}))

	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load stock profiles", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: false}, profiles)
	var readCtx tools.ToolContext
	readCtx.Host.SessionScratchDir = "/tmp/fixture-scratch"
	readCtx.Host.SessionOutputDir = "/tmp/fixture-output"
	_, resolveErr := projectpaths.ResolveRead(t.Context(), boundary, readCtx, controlPlaneFile)
	var resolveRej *toolrejection.ToolReject
	if !errors.As(resolveErr, &resolveRej) {
		t.Fatalf("projectpaths.ResolveRead: expected *ToolReject, got %v", resolveErr)
	}
	add("projectpaths_control_plane", "read",
		"param github.com/lycaon/lycaon/internal/tools/projectpaths.controlPlaneReject.modelPath",
		policycode.SandboxControlPlaneDenied.String(), resolveRej)

	sockDir, err := os.MkdirTemp("/tmp", "b3-") //nolint:usetesting // Unix socket paths have a kernel byte limit.
	contractcheck.FailErr(t, "mktemp fixture socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "fixture.sock")
	ln, err := net.Listen("unix", sockPath)
	contractcheck.FailErr(t, "listen fixture unix socket", err)
	t.Cleanup(func() { _ = ln.Close() })

	grant, err := confine.ResolveSocketRequest(sockPath)
	contractcheck.FailErr(t, "resolve fixture unix socket", err)

	sockCtx, sockScope := socketref.WithScope(t.Context())
	defer sockScope.Close()

	binding, err := socketref.CaptureForInvocation(sockCtx, sockPath)
	contractcheck.FailErr(t, "capture fixture unix socket", err)
	retainedGrant := grant
	retainedGrant.Binding = binding

	var sockNilCtx tools.ToolContext
	sockNilCtx.Socket.SocketGrants = []confine.SocketGrant{retainedGrant}
	_, rej := tools.FinalizeSocketGrantsForSpawn(sockCtx, sockNilCtx)
	add("socket_spawn_missing_runtime", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationSocket.SocketCapabilityRuntime",
		policycode.SandboxSocketPermitRequired.String(), rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn), Target: rejectCarrier, Branch: "if =="})

	sockErrCtx := sockNilCtx
	sockErrCtx.Socket.SocketCapabilityRuntime = stubSocketRuntime{err: errors.New("socket permit error")}
	_, rej = tools.FinalizeSocketGrantsForSpawn(sockCtx, sockErrCtx)
	add("socket_spawn_consume_error", "command",
		"(github.com/lycaon/lycaon/internal/tools.SocketCapabilityRuntime).ConsumePermit",
		policycode.SandboxSocketPermitRequired.String(), rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn), Target: rejectCarrier, Branch: "if !="})

	sockFalseCtx := sockNilCtx
	sockFalseCtx.Socket.SocketCapabilityRuntime = stubSocketRuntime{allow: false}
	_, rej = tools.FinalizeSocketGrantsForSpawn(sockCtx, sockFalseCtx)
	add("socket_spawn_consume_false", "command",
		"(github.com/lycaon/lycaon/internal/tools.SocketCapabilityRuntime).ConsumePermit",
		policycode.SandboxSocketPermitRequired.String(), rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn), Target: rejectCarrier, Branch: "if !ok"})

	_, rej = tools.ClaimDeclaredSocket(sockCtx, tools.ToolContext{}, sockPath)
	add("socket_claim_unreviewed", "command",
		"github.com/lycaon/lycaon/internal/tools.reviewedSocketForPath",
		policycode.SandboxSocketPermitRequired.String(), rej)

	unretainedGrant := grant
	unretainedGrant.Binding = socketref.Binding{Enforcement: socketref.KernelPathname}
	var unretainedCtx tools.ToolContext
	unretainedCtx.Socket.SocketGrants = []confine.SocketGrant{unretainedGrant}
	unretainedCtx.Socket.DurableSocketGrants = []confine.SocketGrant{unretainedGrant}
	_, rej = tools.ClaimDeclaredSocket(sockCtx, unretainedCtx, sockPath)
	add("socket_claim_unretained_binding", "command",
		"(github.com/lycaon/lycaon/internal/socketref.Binding).Mode",
		policycode.SandboxSocketPathChanged.String(), rej)

	var execNilCtx tools.ToolContext
	execNilCtx.Execution.HostExecution = true
	_, rej = tools.ConfineRequestForSpawn(t.Context(), execNilCtx, nil)
	add("exec_capability_missing_permit", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationExecution.executionPermit",
		policycode.SandboxExecutionAuthorizationChanged.String(), rej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/tools.finalizeExecutionCapability", Target: rejectCarrier, Branch: "if =="})

	execMismatchCtx := execNilCtx
	execMismatchCtx.Identity.SessionID = "sess-1"
	execMismatchCtx.Identity.ToolCallID = "call-1"
	execMismatchCtx.Invocation.ID = "inv-1"
	execMismatchCtx.StampExecutionApproval(map[string]any{"command": "echo old"}, hitl.ProposedAction{
		Execution: hitl.ActionExecution{ExecutionBoundaryDigest: "stale-boundary-digest"},
	})
	execMismatchCtx.Effects.CanonicalArgs = map[string]any{"command": "echo new"}
	_, rej = tools.ConfineRequestForSpawn(t.Context(), execMismatchCtx, nil)
	add("exec_capability_permit_mismatch", "command",
		"(*github.com/lycaon/lycaon/internal/tools.executionPermit).matchesLocked",
		policycode.SandboxExecutionAuthorizationChanged.String(), rej)

	waitReg := tools.NewDefaultRegistry()
	waitLoop := loopwake.NewLoopEngine()
	contractcheck.FailErr(t, "register wait tool", loopwake.RegisterWaitTool(
		waitReg,
		waitLoop.Subscriptions,
		loopwake.WaitToolDeps{WorkerKnown: func(context.Context, string, string) (bool, error) { return false, nil }},
	))
	_, portWaitErr := waitReg.Run(t.Context(), "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "port_ready", "host": "localhost", "port": 8080}},
	}, tools.ToolContext{})
	var portWaitRej *toolrejection.ToolReject
	if !errors.As(portWaitErr, &portWaitRej) {
		t.Fatalf("wait port_ready: expected *ToolReject, got %v", portWaitErr)
	}
	add("wait_port_ready_loopback_denied", "wait",
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		policycode.SandboxTryLoopbackConnect.String(), portWaitRej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/coordinator/loopwake.validateConditionAuthority", Target: rejectCarrier, Branch: "case WaitTriggerPortReady"})

	_, httpWaitErr := waitReg.Run(t.Context(), "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}},
	}, tools.ToolContext{})
	var httpWaitRej *toolrejection.ToolReject
	if !errors.As(httpWaitErr, &httpWaitRej) {
		t.Fatalf("wait http_ready: expected *ToolReject, got %v", httpWaitErr)
	}
	add("wait_http_ready_loopback_denied", "wait",
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		policycode.SandboxTryLoopbackConnect.String(), httpWaitRej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/coordinator/loopwake.validateConditionAuthority", Target: rejectCarrier, Branch: "case WaitTriggerHTTPReady"})

	add("toolrejection_refuse_loopback_port", "fetch_url",
		"github.com/lycaon/lycaon/internal/httpaction.hopLoopbackTarget",
		policycode.SandboxTryLoopbackConnect.String(),
		toolrejection.RefuseLoopbackPort(8080, "http://127.0.0.1:8080"))

	nativeContract, ok := toolcontract.Lookup("http_request")
	if !ok {
		t.Fatal("http_request contract missing")
	}
	nativeReject := capabilityrequest.ValidateNativeSocketSupport(nativeContract, []string{sockPath}, socketref.Adapter{Native: socketref.NoRealization})
	add("unsupported native socket", "http_request", "field github.com/lycaon/lycaon/internal/socketref.Adapter.Native",
		policycode.SandboxSocketPathRefused.String(), nativeReject)
	return out
}

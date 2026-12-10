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
	"github.com/lycaon/lycaon/internal/isolation"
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

func (s stubSocketRuntime) AppliedGrants(string) []confine.SocketGrant { return nil }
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
		if rej == nil || rej.Code != wantCode {
			t.Fatalf("%s: got %+v, want *ToolReject(%s)", state, rej, wantCode)
		}
		out = append(out, rejectinventory.Witness{
			Sources: sources,
			Tool:      tool,
			Recipient: "coordinator",
			State:     state,
			Decision:  decision,
			Code:      rej.Code,
		})
	}

	stateRoot := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, stateRoot)
	controlPlaneFile := filepath.Join(stateRoot, "fixture.txt")
	contractcheck.FailErr(t, "write isolated control-plane fixture", os.WriteFile(controlPlaneFile, []byte("fixture"), 0o600))

	// 1. internal/tools/confine_roots.go:89 (ValidateAttachedRootsForAction).
	add("confine_roots_control_plane_path", "command",
		"param github.com/lycaon/lycaon/internal/tools.writeRootRefusalReject.err",
		isolation.CodeCapabilityRequestInvalid,
		tools.ValidateAttachedRootsForAction([]string{controlPlaneFile}))

	// 2. internal/tools/projectpaths/projectpaths.go:58 (ResolveRead).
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
		isolation.CodeControlPlaneDenied, resolveRej)

	// 3. internal/tools/socket_spawn.go (all 5 sites: lines 40, 47, 53, 77, 83).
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
		isolation.CodeSocketPermitRequired, rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn), Target: rejectCarrier, Branch: "if =="})

	sockErrCtx := sockNilCtx
	sockErrCtx.Socket.SocketCapabilityRuntime = stubSocketRuntime{err: errors.New("socket permit error")}
	_, rej = tools.FinalizeSocketGrantsForSpawn(sockCtx, sockErrCtx)
	add("socket_spawn_consume_error", "command",
		"(github.com/lycaon/lycaon/internal/tools.SocketCapabilityRuntime).ConsumePermit",
		isolation.CodeSocketPermitRequired, rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn), Target: rejectCarrier, Branch: "if !="})

	sockFalseCtx := sockNilCtx
	sockFalseCtx.Socket.SocketCapabilityRuntime = stubSocketRuntime{allow: false}
	_, rej = tools.FinalizeSocketGrantsForSpawn(sockCtx, sockFalseCtx)
	add("socket_spawn_consume_false", "command",
		"(github.com/lycaon/lycaon/internal/tools.SocketCapabilityRuntime).ConsumePermit",
		isolation.CodeSocketPermitRequired, rej,
		rejectinventory.Source{Function: rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn), Target: rejectCarrier, Branch: "if !ok"})

	// ClaimDeclaredSocket line 83: no reviewed socket authority for this call.
	_, rej = tools.ClaimDeclaredSocket(sockCtx, tools.ToolContext{}, sockPath)
	add("socket_claim_unreviewed", "command",
		"github.com/lycaon/lycaon/internal/tools.reviewedSocketForPath",
		isolation.CodeSocketPermitRequired, rej)

	// ClaimDeclaredSocket line 77: durable grant with unretained binding mode.
	unretainedGrant := grant
	unretainedGrant.Binding = socketref.Binding{Enforcement: socketref.KernelPathname}
	var unretainedCtx tools.ToolContext
	unretainedCtx.Socket.SocketGrants = []confine.SocketGrant{unretainedGrant}
	unretainedCtx.Socket.DurableSocketGrants = []confine.SocketGrant{unretainedGrant}
	_, rej = tools.ClaimDeclaredSocket(sockCtx, unretainedCtx, sockPath)
	add("socket_claim_unretained_binding", "command",
		"(github.com/lycaon/lycaon/internal/socketref.Binding).Mode",
		isolation.CodeSocketPathChanged, rej)

	// 4. internal/tools/execution_capability.go (all 2 sites: lines 74, 79 via ConfineRequestForSpawn).
	var execNilCtx tools.ToolContext
	execNilCtx.Execution.HostExecution = true
	_, rej = tools.ConfineRequestForSpawn(t.Context(), execNilCtx, nil)
	add("exec_capability_missing_permit", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationExecution.executionPermit",
		isolation.CodeExecutionAuthorizationChanged, rej,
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
		isolation.CodeExecutionAuthorizationChanged, rej)

	// 5. internal/coordinator/loopwake/wait_authority.go (all 2 sites: lines 47, 62 via RegisterWaitTool).
	waitReg := tools.NewDefaultRegistry()
	waitLoop := loopwake.NewLoopEngine()
	contractcheck.FailErr(t, "register wait tool", loopwake.RegisterWaitTool(
		waitReg,
		waitLoop.Subscriptions,
		loopwake.WaitToolDeps{WorkerKnown: func(context.Context, string, string) bool { return false }},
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
		isolation.CodeTryLoopbackConnect, portWaitRej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/coordinator/loopwake.validateConditionAuthority", Target: rejectCarrier, Branch: "case \"port_ready\""})

	_, httpWaitErr := waitReg.Run(t.Context(), "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}},
	}, tools.ToolContext{})
	var httpWaitRej *toolrejection.ToolReject
	if !errors.As(httpWaitErr, &httpWaitRej) {
		t.Fatalf("wait http_ready: expected *ToolReject, got %v", httpWaitErr)
	}
	add("wait_http_ready_loopback_denied", "wait",
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		isolation.CodeTryLoopbackConnect, httpWaitRej,
		rejectinventory.Source{Function: "github.com/lycaon/lycaon/internal/coordinator/loopwake.validateConditionAuthority", Target: rejectCarrier, Branch: "case \"http_ready\""})

	// 6. internal/toolrejection/tool_reject.go:82 (RefuseLoopbackPort).
	add("toolrejection_refuse_loopback_port", "fetch_url",
		"github.com/lycaon/lycaon/internal/httpaction.hopLoopbackTarget",
		isolation.CodeTryLoopbackConnect,
		toolrejection.RefuseLoopbackPort(8080, "http://127.0.0.1:8080"))

	nativeContract, ok := toolcontract.Lookup("http_request")
	if !ok {
		t.Fatal("http_request contract missing")
	}
	nativeReject := capabilityrequest.ValidateNativeSocketSupport(nativeContract, []string{sockPath}, socketref.Adapter{Native: socketref.NoRealization})
	add("unsupported native socket", "http_request", "field github.com/lycaon/lycaon/internal/socketref.Adapter.Native",
		isolation.CodeSocketPathRefused, nativeReject)
	return out
}

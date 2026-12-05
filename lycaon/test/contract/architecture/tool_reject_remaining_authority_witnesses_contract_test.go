package contract

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/sandbox"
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

// batch3AuthorityScope selects the 12 spawn-boundary, execution-permit,
// project-path, loopback-wait, and loopback-port structured authority refusal
// sites enforced in this file (strictly disjoint from #3122 and #3129).
func batch3AuthorityScope(site rejectinventory.Site) bool {
	return site.Rel == "internal/tools/socket_spawn.go" ||
		site.Rel == "internal/tools/execution_capability.go" ||
		site.Rel == "internal/tools/confine_roots.go" ||
		site.Rel == "internal/tools/projectpaths/projectpaths.go" ||
		site.Rel == "internal/coordinator/loopwake/wait_authority.go" ||
		site.Rel == "internal/toolrejection/tool_reject.go"
}

func collectBatch3AuthorityWitnesses(t *testing.T) []rejectinventory.Witness {
	t.Helper()
	var out []rejectinventory.Witness
	add := func(state, tool, decision, wantCode string, rej *toolrejection.ToolReject) {
		t.Helper()
		if rej == nil || rej.Code != wantCode {
			t.Fatalf("%s: got %+v, want *ToolReject(%s)", state, rej, wantCode)
		}
		out = append(out, rejectinventory.Witness{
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

	// The standing-root and reviewed-grant paths refuse the isolated state directory for different reasons.
	attached := tools.ValidateAttachedRootsForAction([]string{stateRoot})
	if attached == nil || attached.Code != isolation.CodeCapabilityRequestInvalid || attached.Data["reason"] != confine.WriteRootCodeSecretStore {
		t.Fatalf("standing state root: got %+v, want a secret-store refusal", attached)
	}
	add("confine_roots_control_plane", "command",
		"param github.com/lycaon/lycaon/internal/tools.writeRootRefusalReject.err",
		isolation.CodeControlPlaneDenied,
		tools.ValidateGrantedRootsForAction([]string{stateRoot}))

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
	sockPath := refusalWitnessSocket(t)

	grant, err := confine.ResolveSocketRequest(sockPath)
	contractcheck.FailErr(t, "resolve fixture unix socket", err)

	var sockNilCtx tools.ToolContext
	sockNilCtx.Socket.SocketGrants = []confine.SocketGrant{grant}
	_, rej := tools.FinalizeSocketGrantsForSpawn(t.Context(), sockNilCtx)
	add("socket_spawn_missing_runtime", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationSocket.SocketCapabilityRuntime",
		isolation.CodeSocketPermitRequired, rej)

	sockErrCtx := sockNilCtx
	sockErrCtx.Socket.SocketCapabilityRuntime = stubSocketRuntime{err: errors.New("socket permit error")}
	_, rej = tools.FinalizeSocketGrantsForSpawn(t.Context(), sockErrCtx)
	add("socket_spawn_consume_error", "command",
		"(github.com/lycaon/lycaon/internal/tools.SocketCapabilityRuntime).ConsumePermit",
		isolation.CodeSocketPermitRequired, rej)

	sockFalseCtx := sockNilCtx
	sockFalseCtx.Socket.SocketCapabilityRuntime = stubSocketRuntime{allow: false}
	_, rej = tools.FinalizeSocketGrantsForSpawn(t.Context(), sockFalseCtx)
	add("socket_spawn_consume_false", "command",
		"(github.com/lycaon/lycaon/internal/tools.SocketCapabilityRuntime).ConsumePermit",
		isolation.CodeSocketPermitRequired, rej)

	// ClaimDeclaredSocket line 83: no reviewed socket authority for this call.
	_, rej = tools.ClaimDeclaredSocket(t.Context(), tools.ToolContext{}, sockPath)
	add("socket_claim_unreviewed", "command",
		rejectinventory.DecisionIdentity(tools.FinalizeSocketGrantsForSpawn),
		isolation.CodeSocketPermitRequired, rej)

	// ClaimDeclaredSocket line 77: durable grant with unretained binding mode.
	var unretainedCtx tools.ToolContext
	unretainedCtx.Socket.SocketGrants = []confine.SocketGrant{grant}
	unretainedCtx.Socket.DurableSocketGrants = []confine.SocketGrant{grant}
	_, rej = tools.ClaimDeclaredSocket(t.Context(), unretainedCtx, sockPath)
	add("socket_claim_unretained_binding", "command",
		"(github.com/lycaon/lycaon/internal/socketref.Binding).Mode",
		isolation.CodeSocketPathChanged, rej)

	// 4. internal/tools/execution_capability.go (all 2 sites: lines 74, 79 via ConfineRequestForSpawn).
	var execNilCtx tools.ToolContext
	execNilCtx.Execution.HostExecution = true
	_, rej = tools.ConfineRequestForSpawn(t.Context(), execNilCtx, nil)
	add("exec_capability_missing_permit", "command",
		"field github.com/lycaon/lycaon/internal/tools.InvocationExecution.executionPermit",
		isolation.CodeExecutionAuthorizationChanged, rej)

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
	contractcheck.FailErr(t, "register wait tool", loopwake.RegisterWaitTool(waitReg, waitLoop.Subscriptions, loopwake.WaitToolDeps{
		WorkerKnown: func(context.Context, string, string) bool { return false },
	}))
	_, portWaitErr := waitReg.Run(t.Context(), "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "port_ready", "host": "localhost", "port": 8080}},
	}, tools.ToolContext{})
	var portWaitRej *toolrejection.ToolReject
	if !errors.As(portWaitErr, &portWaitRej) {
		t.Fatalf("wait port_ready: expected *ToolReject, got %v", portWaitErr)
	}
	add("wait_port_ready_loopback_denied", "wait",
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		isolation.CodeTryLoopbackConnect, portWaitRej)

	_, httpWaitErr := waitReg.Run(t.Context(), "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "http_ready", "url": "http://127.0.0.1:8080/health"}},
	}, tools.ToolContext{})
	var httpWaitRej *toolrejection.ToolReject
	if !errors.As(httpWaitErr, &httpWaitRej) {
		t.Fatalf("wait http_ready: expected *ToolReject, got %v", httpWaitErr)
	}
	add("wait_http_ready_loopback_denied", "wait",
		"field github.com/lycaon/lycaon/internal/tools.InvocationLocal.LoopbackConnectGranted",
		isolation.CodeTryLoopbackConnect, httpWaitRej)

	// 6. internal/toolrejection/tool_reject.go:82 (RefuseLoopbackPort).
	add("toolrejection_refuse_loopback_port", "fetch_url",
		"github.com/lycaon/lycaon/internal/httpaction.hopLoopbackTarget",
		isolation.CodeTryLoopbackConnect,
		toolrejection.RefuseLoopbackPort(8080, "http://127.0.0.1:8080"))

	return out
}

// TestBatch3AuthorityRefusalSitesHaveExecutableWitnesses enforces executable
// production occurrence witnesses across all 12 spawn-boundary, execution-permit,
// project-path, loopback-wait, and loopback-port authority refusal sites.
func refusalWitnessSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "pw-refusal-") //nolint:usetesting // Unix socket paths have a kernel byte limit.
	contractcheck.FailErr(t, "create short socket fixture directory", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "fixture.sock")
	listener, err := net.Listen("unix", path)
	contractcheck.FailErr(t, "listen on fixture unix socket", err)
	t.Cleanup(func() { _ = listener.Close() })
	return path
}

func TestBatch3AuthorityRefusalSitesHaveExecutableWitnesses(t *testing.T) {
	inv := scanToolRejectEmission(t)
	inScopeTotal := 0
	for _, s := range inv.Sites {
		if s.Authority && batch3AuthorityScope(s) {
			inScopeTotal++
		}
	}
	if inScopeTotal == 0 {
		t.Fatal("batch 3 authority scope matched zero sites")
	}
	witnesses := collectBatch3AuthorityWitnesses(t)
	unwitnessed := rejectinventory.UnwitnessedDecisions(inv, batch3AuthorityScope, witnesses)
	t.Logf("batch 3 authority refusals: %d/%d witnessed (%d unwitnessed)",
		inScopeTotal-len(unwitnessed), inScopeTotal, len(unwitnessed))
	for _, f := range unwitnessed {
		t.Errorf("unwitnessed batch 3 authority refusal: %s", f.String())
	}
}

// Negative control: dropping an executable witness from the batch 3 scope must
// fail rejectinventory.UnwitnessedDecisions and identify the affected site by
// file, code, and decision route.
func TestBatch3AuthorityRefusalWitnessGateDetectsUnwitnessedSite(t *testing.T) {
	inv := scanToolRejectEmission(t)
	witnesses := collectBatch3AuthorityWitnesses(t)
	if got := rejectinventory.UnwitnessedDecisions(inv, batch3AuthorityScope, witnesses); len(got) != 0 {
		t.Fatalf("unmodified neighbour had unwitnessed sites: %v", got)
	}
	withoutConfine := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
		return w.State == "confine_roots_control_plane"
	})
	findings := rejectinventory.UnwitnessedDecisions(inv, batch3AuthorityScope, withoutConfine)
	if len(findings) != 1 || findings[0].Site.Rel != "internal/tools/confine_roots.go" {
		t.Fatalf("expected 1 finding for confine_roots.go, got %v", findings)
	}
	withoutExecMismatch := slices.DeleteFunc(slices.Clone(witnesses), func(w rejectinventory.Witness) bool {
		return w.State == "exec_capability_permit_mismatch"
	})
	execFindings := rejectinventory.UnwitnessedDecisions(inv, batch3AuthorityScope, withoutExecMismatch)
	if len(execFindings) != 1 || execFindings[0].Site.Rel != "internal/tools/execution_capability.go" {
		t.Fatalf("expected 1 finding for execution_capability.go permit mismatch, got %v", execFindings)
	}
}

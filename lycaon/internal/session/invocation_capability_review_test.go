package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type capabilityReviewCheckpoints struct {
	cannedWriteRootCheckpoints
	requests      []hitl.CheckpointRequest
	authority     *settings.RuleApprovalGate
	write, read   *approvalstate.SandboxPathGrantRuntime
	sockets       *approvalstate.SocketCapabilityRuntime
	listen        *approvalstate.SandboxPortGrantRuntime
	loopback      *approvalstate.SandboxPortGrantRuntime
	omitRead      bool
	once          bool
	afterApproval func()
}

func (c *capabilityReviewCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.requests = append(c.requests, req)
	if err := req.ApprovalPlan.Validate(); err != nil {
		return nil, err
	}
	if c.approve {
		option, ok := req.ApprovalPlan.Option(req.ApprovalPlan.RecommendedOptionID)
		if c.once {
			ok = false
			for _, offered := range req.ApprovalPlan.Options {
				if offered.Rung == hitl.ApprovalRungOnce && !offered.Disabled {
					option, ok = offered, true
				}
			}
		}
		if !ok || option.Disabled {
			return nil, fmt.Errorf("review has no selectable recommendation")
		}
		for _, delta := range option.Authority {
			c.install(delta)
		}
		if c.afterApproval != nil {
			c.afterApproval()
		}
	}
	return &hitl.CheckpointResponse{CheckpointID: "cp-1", Status: api.CheckpointStatusPending}, nil
}

func (c *capabilityReviewCheckpoints) install(delta hitl.ApprovalAuthorityDelta) {
	if delta.Kind != hitl.AuthorityGrant || delta.Grant == nil {
		return
	}
	if delta.Grant.Predicate.Path != nil && delta.Grant.Predicate.Path.Access == pathgrant.AccessRead && c.omitRead {
		return
	}
	if c.authority != nil {
		grant := *delta.Grant
		if !grant.Granted() {
			grant.GrantedByPersonID = testutil.HostOwner().ID
		}
		_, _ = c.authority.ApplyGrant(grant)
	}
}

type capabilityReviewFixture struct {
	executor    *toolexecution.Executor
	checkpoints *capabilityReviewCheckpoints
	context     tools.ToolContext
	args        map[string]any
	invocations int
	wantPaths   bool
	onlyRead    bool
	readPaths   []string
	writeRoots  []string
}

func newCapabilityReviewFixture(t *testing.T, approve bool) *capabilityReviewFixture {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cap-review-") //nolint:usetesting // Unix socket paths must fit sockaddr_un.
	testutil.FailErr(t, "create socket directory", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove socket directory", os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", socket)
	testutil.FailErr(t, "listen on fixture socket", err)
	t.Cleanup(func() { testutil.FailErr(t, "close fixture socket", listener.Close()) })
	// A writable directory outside the project and default cache roots lets
	// directory-creation preflight succeed while still requiring review.
	write := filepath.Join(fspath.CanonicalPath(dir), "build-state")
	read := filepath.Join(fspath.CanonicalPath(t.TempDir()), "protected-config")
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create fixture approval store", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	ruleGate := authority.(*settings.RuleApprovalGate)
	t.Cleanup(ruleGate.Close)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessWrite)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(ruleGate.PathGrants, pathgrant.AccessRead)
	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionListen)
	loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
	loopbackRT.SetPortGrantsSource(ruleGate.PortGrants, approvalstate.PortDirectionConnect)
	c := &capabilityReviewCheckpoints{
		cannedWriteRootCheckpoints: cannedWriteRootCheckpoints{approve: approve},
		authority:                  ruleGate,
		write:                      writeRT, read: readRT, sockets: approvalstate.NewSocketCapabilityRuntime(ruleGate),
		listen: listenRT, loopback: loopbackRT,
	}
	broker := &WriteRootCheckpointBroker{Store: testutil.StandaloneChats{}, Checkpoints: c, Runtime: c.write, ReadRuntime: c.read, Authority: authority}
	f := &capabilityReviewFixture{checkpoints: c, wantPaths: true, readPaths: []string{read}, writeRoots: []string{write}, context: tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "cap-session",
			ProjectID:  "cap-project",
			ToolCallID: "cap-call",
			Agent:      "implement"},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}},
			ActiveRootID: "root"},
	}, args: map[string]any{"command": "true", "capability_request": map[string]any{
		"write_root": write + string(filepath.Separator), "read_path": read, "socket_paths": []any{socket},
		"local_listen":     map[string]any{"ports": []any{8080}},
		"loopback_connect": map[string]any{"ports": []any{5432}},
	}}}
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register fixture command", registry.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		f.invocations++
		request, reject := tools.ConfineRequestForSpawn(ctx, tc, nil)
		if reject != nil {
			return "", reject
		}
		if !f.onlyRead && (len(request.SocketGrants) != 1 || !request.LocalListen || !request.LoopbackConnect) {
			return "", fmt.Errorf("execution missed reviewed authority: %+v", request)
		}
		if f.wantPaths {
			approvedReads := make([]string, 0, len(request.ProtectedReadGrants))
			for _, grant := range request.ProtectedReadGrants {
				approvedReads = append(approvedReads, grant.ApprovedPath)
			}
			slices.Sort(approvedReads)
			wantReads := make([]string, 0, len(f.readPaths))
			for _, p := range f.readPaths {
				wantReads = append(wantReads, pathgrant.Canonical(p))
			}
			slices.Sort(wantReads)
			if !slices.Equal(approvedReads, wantReads) {
				return "", fmt.Errorf("execution missed reviewed paths: %+v", request)
			}
			if !f.onlyRead {
				for _, root := range f.writeRoots {
					if !slices.Contains(request.GrantedWriteRoots, root) {
						return "", fmt.Errorf("execution missed reviewed write root %s", root)
					}
				}
			}
		}
		return "verified", nil
	}))
	f.executor = toolexecution.NewExecutor(nil, registry, "implement")
	f.executor.Approvals.SetCheckpointManager(t.Context(), c, authority)
	f.executor.Capabilities.SetSocketCapabilityRuntime(c.sockets)
	f.executor.Boundary.SetSessionWriteRootOverlay(broker.SessionWriteRoots)
	f.executor.Boundary.SetSessionReadPathOverlay(broker.SessionReadPaths)
	f.executor.Boundary.SetWriteRootPreflight(func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, path string) (toolexecution.PathPreflightResult, error) {
		declared, _ := capabilityrequest.ParseCapabilityRequest(args)
		result, err := broker.Authorize(ctx, command.SandboxWriteRootAsk{SessionID: tc.Identity.SessionID, ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID, ProjectDir: tc.ActiveRootPath(), ToolName: tool, ProposedWriteRoot: path,
			CreateDirectory: declared != nil && slices.Contains(declared.DirectoryWriteRoots, path)})
		return toolexecution.PathPreflightResult{
			Authorized: result.Authorized, DenialCause: result.DenialCause,
			ApprovalResolvedBy: result.ApprovalResolvedBy,
			DeniedRules:        result.DeniedRules, UserGuidance: result.UserGuidance,
		}, err
	})
	f.executor.Boundary.SetReadPathPreflight(func(ctx context.Context, tool string, _ map[string]any, tc tools.ToolContext, path string) (toolexecution.PathPreflightResult, error) {
		result, err := broker.AuthorizeRead(ctx, command.SandboxReadPathAsk{SessionID: tc.Identity.SessionID, ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID, ProjectDir: tc.ActiveRootPath(), ToolName: tool, ProposedReadPath: path, ReadDenyPaths: f.readPaths})
		return toolexecution.PathPreflightResult{
			Authorized: result.Authorized, DenialCause: result.DenialCause,
			ApprovalResolvedBy: result.ApprovalResolvedBy,
			DeniedRules:        result.DeniedRules, UserGuidance: result.UserGuidance,
		}, err
	})
	f.executor.Boundary.SetSessionListenGrant(func(_ context.Context, session, _ string) (bool, []uint16) {
		return c.listen.SessionPortsForProject(session, "")
	})
	f.executor.Boundary.SetSessionLoopbackGrant(func(_ context.Context, session, _ string) (bool, []uint16) {
		return c.loopback.SessionPortsForProject(session, "")
	})
	f.executor.Capabilities.SetLocalNetworkGate(&LocalNetworkCheckpointBroker{Store: testutil.StandaloneChats{}, Checkpoints: c, Listen: c.listen, Loopback: c.loopback, Authority: authority})
	return f
}

func TestInvocationCapabilitiesShareOneReviewAndReuseAuthority(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	secondRoot := filepath.Join(filepath.Dir(f.writeRoots[0]), "logs")
	f.writeRoots = append(f.writeRoots, secondRoot)
	f.args["capability_request"].(map[string]any)["write_root"] = []any{secondRoot + string(filepath.Separator), f.writeRoots[0] + string(filepath.Separator)}
	_, err := f.executor.Invoke(t.Context(), "command", f.args, f.context)
	testutil.FailErr(t, "invoke combined capabilities", err)
	if len(f.checkpoints.requests) != 1 || f.invocations != 1 {
		t.Fatalf("reviews=%d executions=%d, want one each", len(f.checkpoints.requests), f.invocations)
	}
	plan := f.checkpoints.requests[0].ApprovalPlan
	var reviewedWriteRoots []string
	hasReadPath := false
	for _, subj := range plan.PathSubjects {
		switch subj.Access {
		case pathgrant.AccessWrite:
			reviewedWriteRoots = append(reviewedWriteRoots, subj.Path)
		case pathgrant.AccessRead:
			hasReadPath = true
		}
	}
	slices.Sort(reviewedWriteRoots)
	if !slices.Equal(reviewedWriteRoots, f.writeRoots) {
		t.Fatalf("reviewed roots = %v, want %v", reviewedWriteRoots, f.writeRoots)
	}
	if !hasReadPath {
		t.Errorf("combined review omitted read path subject")
	}
	for _, kind := range []api.ApprovalTargetKind{api.ApprovalTargetKindPath, api.ApprovalTargetKindSocket, api.ApprovalTargetKindLocalPort} {
		if !slices.ContainsFunc(plan.Subject.Targets, func(target hitl.ApprovalTarget) bool { return target.Kind == kind }) {
			t.Errorf("combined review omitted %s", kind)
		}
	}
	f.context.Identity.ToolCallID = "next-call"
	_, err = f.executor.Invoke(t.Context(), "command", f.args, f.context)
	testutil.FailErr(t, "reuse combined authority", err)
	if len(f.checkpoints.requests) != 1 || f.invocations != 2 {
		t.Fatalf("reuse reviews=%d executions=%d", len(f.checkpoints.requests), f.invocations)
	}
}

func TestInvocationCapabilityRejectionNeverExecutesOrInstalls(t *testing.T) {
	f := newCapabilityReviewFixture(t, false)
	_, err := f.executor.Invoke(t.Context(), "command", f.args, f.context)
	if err == nil || f.invocations != 0 || len(f.checkpoints.requests) != 1 {
		t.Fatalf("denied review: err=%v executions=%d reviews=%d", err, f.invocations, len(f.checkpoints.requests))
	}
	if len(f.checkpoints.write.SessionWriteRoots(f.context.Identity.SessionID, "")) != 0 || len(f.checkpoints.read.SessionWriteRoots(f.context.Identity.SessionID, "")) != 0 || len(f.checkpoints.sockets.AppliedGrants(f.context.Identity.SessionID)) != 0 {
		t.Fatal("denied review installed authority")
	}
}

func TestInvocationCapabilityMissingInstallationStopsExecution(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	f.checkpoints.omitRead = true
	_, err := f.executor.Invoke(t.Context(), "command", f.args, f.context)
	if err == nil || f.invocations != 0 || len(f.checkpoints.requests) != 1 {
		t.Fatalf("missing read grant: err=%v executions=%d reviews=%d", err, f.invocations, len(f.checkpoints.requests))
	}
}

func TestInvocationCapabilityOnceDoesNotAuthorizeLaterCalls(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	f.checkpoints.once, f.wantPaths = true, false
	request := f.args["capability_request"].(map[string]any)
	delete(request, "write_root")
	delete(request, "read_path")
	for i := range 2 {
		f.context.Identity.ToolCallID = fmt.Sprintf("once-call-%d", i)
		_, err := f.executor.Invoke(t.Context(), "command", f.args, f.context)
		testutil.FailErr(t, "invoke with one-action authority", err)
		if len(f.checkpoints.requests) != i+1 || f.invocations != i+1 {
			t.Fatalf("one-action permission leaked or split: reviews=%d executions=%d", len(f.checkpoints.requests), f.invocations)
		}
	}
	if len(f.checkpoints.sockets.AppliedGrants(f.context.Identity.SessionID)) != 0 {
		t.Fatal("once installed a reusable socket grant")
	}
}

func TestInvocationCapabilityInvalidSocketDoesNotPromptForPaths(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	f.args["capability_request"].(map[string]any)["socket_paths"] = []any{filepath.Join(t.TempDir(), "missing.sock")}
	_, err := f.executor.Invoke(t.Context(), "command", f.args, f.context)
	if err == nil || f.invocations != 0 || len(f.checkpoints.requests) != 0 {
		t.Fatalf("invalid socket: err=%v executions=%d reviews=%d", err, f.invocations, len(f.checkpoints.requests))
	}
	if len(f.checkpoints.write.SessionWriteRoots(f.context.Identity.SessionID, "")) != 0 || len(f.checkpoints.read.SessionWriteRoots(f.context.Identity.SessionID, "")) != 0 {
		t.Fatal("failed preparation installed path grants")
	}
}

func TestInvocationCapabilityChangedSocketStopsAfterReview(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	request := f.args["capability_request"].(map[string]any)
	original := request["socket_paths"].([]any)[0].(string)
	link := filepath.Join(filepath.Dir(original), "current.sock")
	next := filepath.Join(filepath.Dir(original), "next.sock")
	listener, err := net.Listen("unix", next)
	testutil.FailErr(t, "listen on replacement socket", err)
	t.Cleanup(func() { testutil.FailErr(t, "close replacement socket", listener.Close()) })
	testutil.FailErr(t, "link original socket", os.Symlink(original, link))
	request["socket_paths"] = []any{link}
	f.checkpoints.afterApproval = func() {
		testutil.FailErr(t, "remove original socket link", os.Remove(link))
		testutil.FailErr(t, "retarget socket link", os.Symlink(next, link))
	}
	_, err = f.executor.Invoke(t.Context(), "command", f.args, f.context)
	if err == nil || f.invocations != 0 || len(f.checkpoints.requests) != 1 {
		t.Fatalf("changed socket: err=%v executions=%d reviews=%d", err, f.invocations, len(f.checkpoints.requests))
	}
}

func TestPreparedCapabilityDenialPreservesConcurrentCheckpoint(t *testing.T) {
	runtime := approvalstate.NewSandboxPathGrantRuntime()
	path := filepath.Join(t.TempDir(), "shared")
	key, err := approvalstate.WritePathAskKey(path)
	testutil.FailErr(t, "WritePathAskKey", err)
	begin, _ := runtime.Begin("session", key, "other-call")
	if begin != approvalstate.SandboxAskMint {
		t.Fatalf("reserve concurrent checkpoint: %v", begin)
	}
	runtime.RegisterPending("session", key, "other-checkpoint")

	begin, checkpoint := runtime.Begin("session", key, "later-call")
	if begin != approvalstate.SandboxAskJoin || checkpoint != "other-checkpoint" {
		t.Fatalf("prepared denial lost concurrent checkpoint: %v %q", begin, checkpoint)
	}
}

func TestInvocationCapabilityOnceKeepsSecretReviewStable(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	f.checkpoints.once, f.wantPaths = true, false
	request := f.args["capability_request"].(map[string]any)
	delete(request, "write_root")
	delete(request, "read_path")
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, f.context.Identity.ProjectID)
	testdbseed.InsertSession(t, database, f.context.Identity.SessionID, f.context.Identity.ProjectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets, Context: "capability review test",
	}, func(string) bool { return true })
	service := secretcap.NewWithStore(database, values, nil)
	meta, err := service.CreateSettingsSecret(t.Context(), secretcap.CreateSettingsSecretRequest{
		ProjectID: f.context.Identity.ProjectID, PersonID: testdbseed.OwnerID(t, database), OperationID: "fixture-secret", Name: "Service password",
		Purpose: "local service", Value: "capability-review-fixture-password",
	})
	testutil.FailErr(t, "create protected fixture value", err)
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build fixture secret matcher", err)
	fingerprinter, err := secretmatch.NewFingerprinter([]byte(strings.Repeat("h", 32)))
	testutil.FailErr(t, "build fixture fingerprinter", err)
	matcher.SetFingerprinter(fingerprinter)
	f.executor.Secrets.SetSecretResolver(service)
	f.executor.Secrets.SetSecretMatcher(matcher)
	f.args["command"] = "setup --password " + meta.Reference
	_, err = f.executor.Invoke(t.Context(), "command", f.args, f.context)
	testutil.FailErr(t, "invoke capabilities with one-action disclosure", err)
	if len(f.checkpoints.requests) != 1 || f.invocations != 1 {
		t.Fatalf("disclosure split capability review: reviews=%d executions=%d", len(f.checkpoints.requests), f.invocations)
	}
	if !slices.ContainsFunc(f.checkpoints.requests[0].ApprovalPlan.Subject.Targets, func(target hitl.ApprovalTarget) bool { return target.Kind == "secret" }) {
		t.Fatal("combined review omitted disclosure")
	}
}

func TestProtectedReadSetSharesOneReview(t *testing.T) {
	f := newCapabilityReviewFixture(t, true)
	f.onlyRead = true
	dir := filepath.Dir(f.readPaths[0])
	f.readPaths = []string{filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")}
	f.args["capability_request"] = map[string]any{"read_path": []any{f.readPaths[2], f.readPaths[0], f.readPaths[1]}}
	_, err := f.executor.Invoke(t.Context(), "command", f.args, f.context)
	testutil.FailErr(t, "invoke with exact protected reads", err)
	if len(f.checkpoints.requests) != 1 || f.invocations != 1 {
		t.Fatalf("reviews = %d, command calls = %d", len(f.checkpoints.requests), f.invocations)
	}
	var reviewed []string
	for _, subj := range f.checkpoints.requests[0].ApprovalPlan.PathSubjects {
		if subj.Access == pathgrant.AccessRead {
			reviewed = append(reviewed, subj.Path)
		}
	}
	slices.Sort(reviewed)
	wantReviewed := make([]string, 0, len(f.readPaths))
	for _, p := range f.readPaths {
		wantReviewed = append(wantReviewed, pathgrant.Canonical(p))
	}
	slices.Sort(wantReviewed)
	if !slices.Equal(reviewed, wantReviewed) {
		t.Fatalf("approved paths = %v, want %v", reviewed, wantReviewed)
	}
}

func TestSettledPathRefusalsShareOneFutureReview(t *testing.T) {
	f := newCapabilityReviewFixture(t, false)
	broker := &WriteRootCheckpointBroker{
		Authority:   settings.BypassApprovalGate{},
		Store:       testutil.StandaloneChats{},
		Checkpoints: f.checkpoints, Runtime: f.checkpoints.write, ReadRuntime: f.checkpoints.read,
		ApprovalsDisabled: func(string) bool { return true },
	}
	write := filepath.Join(f.writeRoots[0], "report")
	read := f.readPaths[0]
	in := command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID: f.context.Identity.SessionID, ProjectID: f.context.Identity.ProjectID,
			ToolCallID: "finished-call", ProjectDir: f.context.ActiveRootPath(), ToolName: "command", Command: "build",
		},
		ActionID:      "finished-action",
		ReadDenyPaths: []string{read},
		Observation: confine.Observation{
			Applied: true, TerminationReason: "exited",
			Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{
					{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: write, Count: 1},
					{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: write, Count: 1},
					{Operation: "file-read-data", Layer: confine.FloorReadConfigured, Recovery: confine.RecoverReadPath, Target: read, Count: 1},
				},
			},
		},
	}
	broker.ReviewPathRefusals(t.Context(), in)
	if len(f.checkpoints.requests) != 0 {
		t.Fatalf("a successful action caused %d reviews", len(f.checkpoints.requests))
	}
	in.Observation.FailedStages = []string{"build"}
	in.Observation = confinetest.Judged(in.Observation)
	broker.ReviewPathRefusals(t.Context(), in)
	if len(f.checkpoints.requests) != 1 || f.invocations != 0 {
		t.Fatalf("reviews = %d, executions = %d", len(f.checkpoints.requests), f.invocations)
	}
	req := f.checkpoints.requests[0]
	if req.ToolCallID != in.ToolCallID || req.ProposedAction.Invocation.ActionID != in.ActionID {
		t.Fatalf("review lost the finished action identity: %+v", req.ProposedAction.Invocation)
	}
	targets := map[pathgrant.Access]string{}
	for _, subj := range req.ApprovalPlan.PathSubjects {
		targets[subj.Access] = subj.Path
	}
	if len(req.ApprovalPlan.PathSubjects) != 2 || targets[pathgrant.AccessRead] != pathgrant.Canonical(read) || targets[pathgrant.AccessWrite] != pathgrant.Canonical(write) {
		t.Fatalf("review subjects = %+v", req.ApprovalPlan.PathSubjects)
	}
	in.ActionID = "detached-job"
	broker.ReviewPathRefusals(t.Context(), in)
	if len(f.checkpoints.requests) != 1 {
		t.Fatalf("overlapping observations created %d reviews for one call", len(f.checkpoints.requests))
	}
	if roots := f.checkpoints.write.SessionWriteRoots(in.SessionID, ""); len(roots) != 0 {
		t.Fatalf("pending approval installed write roots: %v", roots)
	}
	if paths := f.checkpoints.read.SessionWriteRoots(in.SessionID, ""); len(paths) != 0 {
		t.Fatalf("pending approval installed read paths: %v", paths)
	}
}

func TestObservedDirectoryRefusalReviewsOnlyTheRequestedFolder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		layer     confine.FloorLayer
		directory bool
	}{
		{name: "observed directory", layer: confine.FloorOutsideWriteRoots, directory: true},
		{name: "generic file creation", layer: confine.FloorOutsideWriteRoots},
		{name: "protected control plane", layer: confine.FloorControlPlane, directory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCapabilityReviewFixture(t, false)
			broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: f.checkpoints, Runtime: f.checkpoints.write}
			parent, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve existing parent", err)
			target := filepath.Join(parent, "new")
			in := command.PathRefusalReview{
				SandboxWriteRootAsk: command.SandboxWriteRootAsk{
					SessionID: f.context.Identity.SessionID, ProjectID: f.context.Identity.ProjectID,
					ToolCallID: "finished-call", ProjectDir: f.context.ActiveRootPath(), ToolName: "command", Command: "build",
				},
				ActionID: "finished-action",
				Observation: confinetest.Judged(confine.Observation{
					Applied: true, TerminationReason: "exited", FailedStages: []string{"build"},
					Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
						Operation: "file-write-create", Layer: tc.layer, Recovery: confine.RecoverWriteRoot,
						Target: target, Count: 1, CreatesDirectory: tc.directory,
					}}},
				}),
			}
			broker.ReviewPathRefusals(t.Context(), in)
			if tc.layer == confine.FloorControlPlane {
				if len(f.checkpoints.requests) != 0 {
					t.Fatal("a protected path received ordinary folder review")
				}
				return
			}
			if len(f.checkpoints.requests) != 1 || f.invocations != 0 {
				t.Fatalf("reviews = %d, executions = %d", len(f.checkpoints.requests), f.invocations)
			}
			plan := f.checkpoints.requests[0].ApprovalPlan
			wantRoot := target
			if len(plan.PathSubjects) != 1 || plan.PathSubjects[0].Path != wantRoot ||
				plan.PathSubjects[0].Folder != tc.directory || len(plan.PathSubjects[0].Create) != 1 {
				t.Fatalf("unexpected folder review: %+v", plan.PathSubjects)
			}
			option, ok := plan.Option(plan.RecommendedOptionID)
			if !ok || len(option.Authority) != 1 || option.Authority[0].Kind != hitl.AuthorityGrant ||
				option.Authority[0].Grant == nil || option.Authority[0].Grant.Predicate.Path == nil ||
				option.Authority[0].Grant.Predicate.Path.Path != wantRoot ||
				option.Authority[0].Grant.Predicate.Path.Access != pathgrant.AccessWrite {
				t.Fatalf("unexpected proposed write authority: %+v", option)
			}
			creation := option.Authority[0].CreateDirectories
			if len(creation) != 1 || creation[0].Path != target || creation[0].File != !tc.directory {
				t.Fatalf("unexpected proposed creation: %+v", creation)
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Fatalf("pending approval created the directory: %v", err)
			}
			if roots := f.checkpoints.write.SessionWriteRoots(in.SessionID, ""); len(roots) != 0 {
				t.Fatalf("pending approval installed write roots: %v", roots)
			}
		})
	}
}

func TestLiveDirectoryAndFileCreationRefusalReviewParity(t *testing.T) {
	if testing.Short() {
		t.Skip("applied confinement is slow to set up")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("live confinement refusal reports require darwin or linux")
	}
	testutil.RequireConfinement(t, confine.Available())
	python := "/usr/bin/python3"
	if _, err := os.Stat(python); err != nil {
		python, err = exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 is required for syscall creation probe")
		}
	}
	// Warm macOS xcrun shim outside the sandbox.
	_, _ = exec.Command(python, "-c", "pass").CombinedOutput()
	confinefixture.RequireRefusalReports(t)

	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable", err)
	projectDir := fspath.CanonicalPath(t.TempDir())

	account, err := user.LookupId(strconv.Itoa(os.Getuid()))
	testutil.FailErr(t, "lookup user", err)
	outsideDir, err := os.MkdirTemp(account.HomeDir, ".paintedwolf-dir-review-") //nolint:usetesting // Must be outside machine temp.
	testutil.FailErr(t, "create outside dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(outsideDir) })
	outsideDir = fspath.CanonicalPath(outsideDir)

	machineTemp, err := os.MkdirTemp("/tmp", "pw-dir-review-") //nolint:usetesting // Exercise real machine temp.
	testutil.FailErr(t, "create machine temp dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(machineTemp) })
	machineTemp = fspath.CanonicalPath(machineTemp)

	const (
		mkdirScript = "import os, sys\nos.mkdir(sys.argv[1])\n"
		fileScript  = "import os, sys\nfd = os.open(sys.argv[1], os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)\nos.close(fd)\n"
	)

	cases := []struct {
		name      string
		parent    string
		child     string
		script    string
		directory bool
	}{
		{name: "outside_folder", parent: outsideDir, child: "new-folder", script: mkdirScript, directory: true},
		{name: "outside_file", parent: outsideDir, child: "new-file", script: fileScript, directory: false},
		{name: "machine_temp_folder", parent: machineTemp, child: "new-folder", script: mkdirScript, directory: true},
		{name: "machine_temp_file", parent: machineTemp, child: "new-file", script: fileScript, directory: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(tc.parent, tc.child)
			c := &confine.Confinement{Roots: []string{projectDir}, Network: confine.NetworkDeny}
			lease, err := confine.BindAction(c, confine.EgressCommand{
				SessionID:   "dir-review-parity",
				ToolName:    "command",
				CommandLine: "probe",
			})
			testutil.FailErr(t, "bind action", err)
			cmd, cleanup, err := confinetest.Command(context.Background(), self, python, []string{"-", target}, *c)
			testutil.FailErr(t, "build confined command", err)
			cmd.Stdin = strings.NewReader(tc.script)
			out, runErr := cmd.CombinedOutput()
			cleanup()
			refusals := lease.SettledRefusals(t.Context())
			lease.Close(t.Context())
			if runErr == nil {
				t.Fatalf("refused creation succeeded unexpectedly\noutput: %s", out)
			}

			wantRoot := target
			matched := false
			for _, r := range refusals.Refusals {
				if r.Operation == "file-write-create" && r.Target == target &&
					r.Recovery == confine.RecoverWriteRoot && r.Grant == wantRoot &&
					r.CreatesDirectory == tc.directory && r.ReviewsDirectoryCreation() == tc.directory {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("expected file-write-create refusal for %s (directory=%v grant=%s): %+v\noutput: %s",
					target, tc.directory, wantRoot, refusals.Refusals, out)
			}

			f := newCapabilityReviewFixture(t, false)
			broker := &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: f.checkpoints, Runtime: f.checkpoints.write}
			in := command.PathRefusalReview{
				SandboxWriteRootAsk: command.SandboxWriteRootAsk{
					SessionID:  f.context.Identity.SessionID,
					ProjectID:  f.context.Identity.ProjectID,
					ToolCallID: "parity-" + tc.name,
					ProjectDir: projectDir,
					ToolName:   "command",
					Command:    "probe",
				},
				ActionID: "parity-action-" + tc.name,
				Observation: confinetest.Judged(confine.Observation{
					Applied:           true,
					TerminationReason: "exited",
					FailedStages:      []string{"probe"},
					Refusals:          refusals,
				}),
			}
			broker.ReviewPathRefusals(t.Context(), in)
			if len(f.checkpoints.requests) != 1 {
				t.Fatalf("emitted reviews = %d, want 1", len(f.checkpoints.requests))
			}
			plan := f.checkpoints.requests[0].ApprovalPlan
			if len(plan.Subject.Targets) != 1 || plan.Subject.Targets[0].Label != wantRoot || len(plan.PathSubjects) != 1 ||
				(plan.PathSubjects[0].Folder && slices.Contains(plan.PathSubjects[0].Create, wantRoot)) != tc.directory {
				t.Fatalf("unexpected review targets = %+v subjects = %+v, want label=%s creating a folder=%v",
					plan.Subject.Targets, plan.PathSubjects, wantRoot, tc.directory)
			}
			opt, ok := plan.Option(plan.RecommendedOptionID)
			if !ok || len(opt.Authority) != 1 || opt.Authority[0].Kind != hitl.AuthorityGrant ||
				opt.Authority[0].Grant == nil || opt.Authority[0].Grant.Predicate.Path == nil ||
				opt.Authority[0].Grant.Predicate.Path.Path != wantRoot ||
				opt.Authority[0].Grant.Predicate.Path.Access != pathgrant.AccessWrite {
				t.Fatalf("unexpected proposed write authority: %+v", opt)
			}
			creation := opt.Authority[0].CreateDirectories
			if len(creation) != 1 || creation[0].Path != target || creation[0].File != !tc.directory {
				t.Fatalf("unexpected proposed creation: %+v", creation)
			}
		})
	}
}

type controllablePendingCheckpoints struct {
	cannedWriteRootCheckpoints
	mu               sync.Mutex
	requests         []hitl.CheckpointRequest
	states           map[string]*hitl.CheckpointResponse
	onRequest        func(req hitl.CheckpointRequest)
	pollErrors       map[string]int
	transientErr     error
	permanentErrs    map[string]error
	suppressed       map[string]bool
	suppressedChecks int
	polls            map[string]int
}

func newControllablePendingCheckpoints() *controllablePendingCheckpoints {
	return &controllablePendingCheckpoints{
		states:        make(map[string]*hitl.CheckpointResponse),
		pollErrors:    make(map[string]int),
		permanentErrs: make(map[string]error),
		suppressed:    make(map[string]bool),
		polls:         make(map[string]int),
	}
}

func sessionRealSQLiteBusyError(t *testing.T) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "busy.db")
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(0)&_pragma=journal_mode(DELETE)"
	holder, err := sql.Open("sqlite", dsn)
	testutil.FailErr(t, "open holder", err)
	defer func() { _ = holder.Close() }()
	_, err = holder.Exec(`CREATE TABLE cp(status TEXT)`)
	testutil.FailErr(t, "create table", err)
	reader, err := sql.Open("sqlite", dsn)
	testutil.FailErr(t, "open reader", err)
	defer func() { _ = reader.Close() }()
	_, err = holder.Exec(`BEGIN EXCLUSIVE`)
	testutil.FailErr(t, "begin exclusive", err)
	_, busyErr := reader.Exec(`SELECT status FROM cp LIMIT 1`)
	_, _ = holder.Exec(`ROLLBACK`)
	if !db.IsTransientLock(busyErr) {
		t.Fatalf("expected SQLITE_BUSY error, got %v", busyErr)
	}
	return busyErr
}

func (c *controllablePendingCheckpoints) ApprovalReviewSuppressed(_ context.Context, _, key string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.suppressedChecks++
	return c.suppressed[key], nil
}

func (c *controllablePendingCheckpoints) suppressedCheckCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.suppressedChecks
}

func (c *controllablePendingCheckpoints) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	c.mu.Lock()
	hook := c.onRequest
	c.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	id := fmt.Sprintf("cp-%d", len(c.requests))
	resp := &hitl.CheckpointResponse{CheckpointID: id, Status: api.CheckpointStatusPending}
	c.states[id] = resp
	return resp, nil
}

func (c *controllablePendingCheckpoints) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.polls[checkpointID]++
	if err := c.permanentErrs[checkpointID]; err != nil {
		return nil, err
	}
	if remaining := c.pollErrors[checkpointID]; remaining > 0 {
		c.pollErrors[checkpointID] = remaining - 1
		return nil, c.transientErr
	}
	if resp, ok := c.states[checkpointID]; ok {
		cp := *resp
		return &cp, nil
	}
	return &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: api.CheckpointStatusRejected}, nil
}

func (c *controllablePendingCheckpoints) pollCount(checkpointID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.polls[checkpointID]
}

func (c *controllablePendingCheckpoints) resolve(checkpointID string, resp *hitl.CheckpointResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *resp
	cp.CheckpointID = checkpointID
	c.states[checkpointID] = &cp
}

func (c *controllablePendingCheckpoints) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

func newPendingCoalesceBroker(t *testing.T) (*WriteRootCheckpointBroker, *controllablePendingCheckpoints, string, string) {
	t.Helper()
	cp := newControllablePendingCheckpoints()
	rt := approvalstate.NewSandboxPathGrantRuntime()
	projectDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project dir", err)
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside dir", err)
	return &WriteRootCheckpointBroker{Authority: settings.BypassApprovalGate{}, Store: testutil.StandaloneChats{}, Checkpoints: cp, Runtime: rt}, cp, projectDir, outsideDir
}

func TestPendingPathRefusalReviewCoalescesWithPreExecutionAsk(t *testing.T) {
	t.Run("equivalent_write_root_approved", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		filePath := filepath.Join(outsideDir, "mod.zip")
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
			},
			ActionID: "action-1",
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
				Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
					Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
					Recovery: confine.RecoverWriteRoot, Target: filePath, Count: 1,
				}}},
			}),
		})
		if cp.count() != 1 {
			t.Fatalf("after ReviewPathRefusals: checkpoints = %d, want 1", cp.count())
		}
		done := make(chan command.SandboxWriteRootResult, 1)
		go func() {
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
				ProposedWriteRoot: filePath,
			})
			if err != nil {
				t.Errorf("Authorize error: %v", err)
			}
			done <- res
		}()
		testutil.WaitFor(t, "joined authorize polls cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
		if cp.count() != 1 {
			t.Fatalf("equivalent Authorize minted duplicate card: checkpoints = %d, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		res := <-done
		if !res.Authorized || res.Denied {
			t.Fatalf("joined Authorize result = %+v, want Authorized=true", res)
		}
	})

	t.Run("equivalent_write_root_denied", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		filePath := filepath.Join(outsideDir, "mod.zip")
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
			},
			ActionID: "action-1",
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
				Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
					Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
					Recovery: confine.RecoverWriteRoot, Target: filePath, Count: 1,
				}}},
			}),
		})
		done := make(chan command.SandboxWriteRootResult, 1)
		go func() {
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
				ProposedWriteRoot: filePath,
			})
			if err != nil {
				t.Errorf("Authorize error: %v", err)
			}
			done <- res
		}()
		testutil.WaitFor(t, "joined authorize polls cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
		if cp.count() != 1 {
			t.Fatalf("equivalent Authorize minted duplicate card: checkpoints = %d, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman,
		})
		res := <-done
		if res.Authorized || !res.Denied || res.DenialCause != isolation.PathDenialUserDeclined {
			t.Fatalf("joined Authorize denial = %+v, want Denied with PathDenialUserDeclined", res)
		}
	})
}

func TestPendingPathRefusalReviewDistinctAndStaleBoundaries(t *testing.T) {
	t.Run("directory_creation_stays_distinct", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		missingDir := filepath.Join(outsideDir, "new-dir")
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
			},
			ActionID: "action-1",
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
				Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
					Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
					Recovery: confine.RecoverWriteRoot, Target: missingDir, Count: 1, CreatesDirectory: true,
				}}},
			}),
		})
		done := make(chan command.SandboxWriteRootResult, 1)
		go func() {
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
				ProposedWriteRoot: missingDir,
			})
			if err != nil {
				t.Errorf("Authorize error: %v", err)
			}
			done <- res
		}()
		testutil.WaitFor(t, "distinct authorize mints cp-2", func() bool { return cp.count() >= 2 })
		if cp.count() != 2 {
			t.Fatalf("directory-creation vs write-only checkpoints = %d, want 2 distinct cards", cp.count())
		}
		cp.resolve("cp-2", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		if res := <-done; !res.Authorized {
			t.Fatalf("distinct Authorize result = %+v, want Authorized=true", res)
		}
	})

	t.Run("review_skips_when_authorize_already_pending", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		filePath := filepath.Join(outsideDir, "mod.zip")
		done := make(chan command.SandboxWriteRootResult, 1)
		go func() {
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
				ProposedWriteRoot: filePath,
			})
			if err != nil {
				t.Errorf("Authorize error: %v", err)
			}
			done <- res
		}()
		testutil.WaitFor(t, "authorize mints cp-1", func() bool { return cp.count() >= 1 })
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
			},
			ActionID: "action-2",
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
				Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
					Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
					Recovery: confine.RecoverWriteRoot, Target: filepath.Join(outsideDir, "mod.zip"), Count: 1,
				}}},
			}),
		})
		if cp.count() != 1 {
			t.Fatalf("ReviewPathRefusals minted duplicate over pending Authorize: checkpoints = %d, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		if res := <-done; !res.Authorized {
			t.Fatalf("Authorize result = %+v, want Authorized=true", res)
		}
	})

	t.Run("stale_expired_review_is_replaced_by_fresh_ask", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		filePath := filepath.Join(outsideDir, "mod.zip")
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
			},
			ActionID: "action-1",
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
				Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
					Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
					Recovery: confine.RecoverWriteRoot, Target: filepath.Join(outsideDir, "mod.zip"), Count: 1,
				}}},
			}),
		})
		cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: "expired"})
		done := make(chan command.SandboxWriteRootResult, 1)
		go func() {
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
				ProposedWriteRoot: filePath,
			})
			if err != nil {
				t.Errorf("Authorize error: %v", err)
			}
			done <- res
		}()
		testutil.WaitFor(t, "expired review replaced with cp-2", func() bool { return cp.count() >= 2 })
		if cp.count() != 2 {
			t.Fatalf("expired review was not replaced: checkpoints = %d, want 2", cp.count())
		}
		cp.resolve("cp-2", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		if res := <-done; !res.Authorized {
			t.Fatalf("fresh Authorize result = %+v, want Authorized=true", res)
		}
	})
}

func TestPendingPathRefusalReviewOverlapAndOwnership(t *testing.T) {
	t.Run("overlapping_publication_publishes_once", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		filePath := filepath.Join(outsideDir, "mod.zip")
		synctest.Test(t, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			cp.onRequest = func(_ hitl.CheckpointRequest) {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
			}
			reviewDone := make(chan struct{})
			go func() {
				defer close(reviewDone)
				broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
					SandboxWriteRootAsk: command.SandboxWriteRootAsk{
						SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
						ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
					},
					ActionID: "action-1",
					Observation: confinetest.Judged(confine.Observation{
						Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
						Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
							Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
							Recovery: confine.RecoverWriteRoot, Target: filepath.Join(outsideDir, "mod.zip"), Count: 1,
						}}},
					}),
				})
			}()
			testutil.Receive(t, "first review enters RequestCheckpoint", entered)
			authDone := make(chan command.SandboxWriteRootResult, 1)
			go func() {
				res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
					SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
					ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
					ProposedWriteRoot: filePath,
				})
				if err != nil {
					t.Errorf("Authorize error: %v", err)
				}
				authDone <- res
			}()
			// Wait until Authorize is durably blocked on the in-flight first review
			// reservation before releasing the first review.
			synctest.Wait()
			select {
			case res := <-authDone:
				t.Fatalf("Authorize finished before overlapping ReviewPathRefusals released: %+v", res)
			default:
			}
			close(release)
			testutil.AwaitClosed(t, "ReviewPathRefusals completes", reviewDone)
			testutil.WaitFor(t, "overlapping authorize polls cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
			if cp.count() != 1 {
				t.Fatalf("overlapping publication minted %d cards, want 1", cp.count())
			}
			cp.resolve("cp-1", &hitl.CheckpointResponse{
				Status: api.CheckpointStatusApproved,
				Result: &hitl.DecisionResult{Approved: true},
			})
			if res := testutil.Receive(t, "joined overlapping Authorize completes", authDone); !res.Authorized {
				t.Fatalf("joined overlapping Authorize = %+v, want Authorized=true", res)
			}
		})
	})

	t.Run("transient_poll_error_preserves_live_ownership", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		filePath := filepath.Join(outsideDir, "mod.zip")
		broker.ReviewPathRefusals(t.Context(), command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
			},
			ActionID: "action-1",
			Observation: confinetest.Judged(confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"download"},
				Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
					Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
					Recovery: confine.RecoverWriteRoot, Target: filepath.Join(outsideDir, "mod.zip"), Count: 1,
				}}},
			}),
		})
		cp.mu.Lock()
		cp.transientErr = sessionRealSQLiteBusyError(t)
		cp.pollErrors["cp-1"] = 1
		cp.mu.Unlock()
		done := make(chan command.SandboxWriteRootResult, 1)
		go func() {
			res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
				SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-2",
				ProjectDir: projectDir, ToolName: "command", Command: "go mod download",
				ProposedWriteRoot: filePath,
			})
			if err != nil {
				t.Errorf("Authorize error: %v", err)
			}
			done <- res
		}()
		testutil.WaitFor(t, "authorize polls cp-1 after transient error", func() bool { return cp.pollCount("cp-1") >= 1 })
		if cp.count() != 1 {
			t.Fatalf("transient PollCheckpoint error discarded live card: checkpoints = %d, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		if res := <-done; !res.Authorized {
			t.Fatalf("Authorize after transient poll error = %+v, want Authorized=true", res)
		}
	})

	t.Run("finish_checkpoint_preserves_newer_registration", func(t *testing.T) {
		rt := approvalstate.NewSandboxPathGrantRuntime()
		key, err := approvalstate.WritePathAskKey("/tmp/root")
		testutil.FailErr(t, "WritePathAskKey", err)
		rt.RegisterPending("sess-1", key, "cp-1")
		rt.RegisterPending("sess-1", key, "cp-2")
		rt.FinishCheckpoint("sess-1", key, "cp-1")
		if begin, existing := rt.Begin("sess-1", key, "call-3"); begin != approvalstate.SandboxAskJoin || existing != "cp-2" {
			t.Fatalf("FinishCheckpoint clobbered newer registration: begin=%v existing=%q, want Join cp-2", begin, existing)
		}
		rt.FinishCheckpoint("sess-1", key, "cp-2")
		if begin, _ := rt.Begin("sess-1", key, "call-4"); begin != approvalstate.SandboxAskMint {
			t.Fatalf("matching FinishCheckpoint did not clear registration: begin=%v", begin)
		}
	})
}

func TestPendingPathRefusalReviewSingleUseIsolation(t *testing.T) {
	t.Run("allow_once_card_is_never_shared_across_invocations", func(t *testing.T) {
		singleUse := &hitl.ApprovalPlan{Options: []hitl.ApprovalOption{{ID: "once", Rung: hitl.ApprovalRungOnce}}}
		if !planOffersSingleUse(singleUse) {
			t.Fatal("planOffersSingleUse = false for enabled ApprovalRungOnce")
		}
		chatOnly := &hitl.ApprovalPlan{Options: []hitl.ApprovalOption{{ID: "chat", Rung: hitl.ApprovalRungChat}}}
		if planOffersSingleUse(chatOnly) {
			t.Fatal("planOffersSingleUse = true for chat-only plan")
		}
		disabledOnce := &hitl.ApprovalPlan{Options: []hitl.ApprovalOption{{ID: "once", Rung: hitl.ApprovalRungOnce, Disabled: true}}}
		if planOffersSingleUse(disabledOnce) {
			t.Fatal("planOffersSingleUse = true for disabled ApprovalRungOnce")
		}
	})

	t.Run("single_use_preserves_duplicate_tool_call_guard_while_separating_invocations", func(t *testing.T) {
		cp := newControllablePendingCheckpoints()
		rt := approvalstate.NewSandboxPathGrantRuntime()
		sharedKey, err := approvalstate.WritePathAskKey("/tmp/shared-root")
		testutil.FailErr(t, "WritePathAskKey", err)
		mkReq := func(callID string) sandboxAskRequest {
			return sandboxAskRequest{
				Gate: rt, Checkpoints: cp, InvokingSessionID: "sess-1",
				Key: sharedKey, ToolCallID: callID, ReservationID: callID,
				ProjectID: "proj-1", Tool: "write_root", AskFamily: authzledger.AskFamilyWriteRoot,
				CheckpointLabel:   "write-root",
				AlreadyAuthorized: func() bool { return false },
				BuildCard: func() (sandboxAskCard, error) {
					return sandboxAskCard{
						Title: "Single-use ask",
						Plan:  &hitl.ApprovalPlan{Options: []hitl.ApprovalOption{{ID: "once", Rung: hitl.ApprovalRungOnce}}},
					}, nil
				},
			}
		}
		done1 := make(chan sandboxAskResolution, 1)
		go func() {
			res, err := awaitSandboxAsk(t.Context(), mkReq("call-1"))
			if err != nil {
				t.Errorf("call-1 error: %v", err)
			}
			done1 <- res
		}()
		testutil.WaitFor(t, "authorize mints cp-1", func() bool { return cp.count() >= 1 })
		// Re-delivery of the same invocation ID must be suppressed without minting a second card.
		dupRes, err := awaitSandboxAsk(t.Context(), mkReq("call-1"))
		if err != nil {
			t.Fatalf("duplicate call-1 error: %v", err)
		}
		if dupRes.Answered || dupRes.Raised {
			t.Fatalf("duplicate call-1 = %+v, want suppressed zero resolution", dupRes)
		}
		if cp.count() != 1 {
			t.Fatalf("duplicate call-1 minted extra card: checkpoints = %d, want 1", cp.count())
		}
		// A distinct invocation ID for the same key must get its own distinct card (never join call-1's single-use card).
		done2 := make(chan sandboxAskResolution, 1)
		go func() {
			res, err := awaitSandboxAsk(t.Context(), mkReq("call-2"))
			if err != nil {
				t.Errorf("call-2 error: %v", err)
			}
			done2 <- res
		}()
		testutil.WaitFor(t, "distinct single-use call-2 mints cp-2", func() bool { return cp.count() >= 2 })
		if cp.count() != 2 {
			t.Fatalf("distinct single-use call-2 did not get its own card: checkpoints = %d, want 2", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}})
		cp.resolve("cp-2", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman})
		if res1 := <-done1; !res1.Authorized {
			t.Fatalf("call-1 = %+v, want Authorized=true", res1)
		}
		if res2 := <-done2; res2.Authorized || !res2.Denied {
			t.Fatalf("call-2 = %+v, want Denied=true", res2)
		}
	})
}

func TestAwaitedPathRefusalReviewReturnsThePersonsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer *hitl.CheckpointResponse
		want   []confine.AccessReview
	}{
		{"approved", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}},
			[]confine.AccessReview{{Access: confine.AccessWrite, Answer: confine.AccessApproved}}},
		{"declined", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman, Result: &hitl.DecisionResult{Approved: false}},
			[]confine.AccessReview{{Access: confine.AccessWrite, Answer: confine.AccessDeclined}}},
		{"rejected without a person", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedBySystemDeny}, nil},
		{"expired", &hitl.CheckpointResponse{Status: api.CheckpointStatusExpired}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
			target := filepath.Join(outsideDir, "out.bin")
			in := awaitedWriteReview(projectDir, target, "call-1")
			done := make(chan []confine.AccessReview, 1)
			go func() { done <- broker.ReviewPathRefusals(t.Context(), in) }()
			testutil.WaitFor(t, "the call waits on its card", func() bool { return cp.pollCount("cp-1") >= 1 })
			select {
			case got := <-done:
				t.Fatalf("the review returned before an answer: %+v", got)
			default:
			}
			cp.resolve("cp-1", tc.answer)
			got := <-done
			for i := range tc.want {
				tc.want[i].Path = target
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("answers = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func awaitedWriteReview(projectDir, target, callID string) command.PathRefusalReview {
	return command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: callID,
			ProjectDir: projectDir, ToolName: "command", Command: "build",
		},
		ActionID: "action-" + callID,
		Observation: confinetest.Judged(confine.Observation{
			Applied: true, TerminationReason: "exited", FailedStages: []string{"build"},
			Refusals: confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{{
				Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
				Recovery: confine.RecoverWriteRoot, Target: target, Count: 1,
			}}},
		}),
		Await: true,
	}
}

func TestCallsRefusedTheSamePathShareOneAnswer(t *testing.T) {
	broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
	target := filepath.Join(outsideDir, "out.bin")
	done := make(chan []confine.AccessReview, 2)
	review := func(callID string) {
		done <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, callID))
	}
	go review("call-1")
	testutil.WaitFor(t, "the first call waits", func() bool { return cp.pollCount("cp-1") >= 1 })
	polled := cp.pollCount("cp-1")
	go review("call-2")
	testutil.WaitFor(t, "the second call joins the card", func() bool { return cp.pollCount("cp-1") > polled+1 })
	cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}})
	want := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessApproved}}
	for range 2 {
		if got := <-done; !slices.Equal(got, want) {
			t.Fatalf("answers = %+v, want %+v", got, want)
		}
	}
	if cp.count() != 1 {
		t.Fatalf("one path raised %d cards", cp.count())
	}
}

// A path is on one open card at a time, whether a call was refused it alone or
// together with others.
func TestRefusedPathsAreNotAskedOnASecondCard(t *testing.T) {
	broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
	review := func(callID string, names ...string) {
		in := awaitedWriteReview(projectDir, "", callID)
		refusal := in.Observation.Refusals.Refusals[0]
		in.Await, in.Observation.Refusals.Refusals = false, nil
		for _, name := range names {
			refusal.Target = filepath.Join(outsideDir, name)
			in.Observation.Refusals.Refusals = append(in.Observation.Refusals.Refusals, refusal)
		}
		in.Observation = confinetest.Judged(in.Observation)
		broker.ReviewPathRefusals(t.Context(), in)
	}
	review("call-1", "one")
	review("call-2", "one", "two", "three")
	review("call-3", "two")
	review("call-4", "three", "one")
	if cp.count() != 2 {
		t.Fatalf("three paths raised %d cards, want one for the first and one for the others", cp.count())
	}
	paths := []string{}
	for _, subject := range cp.requests[1].ApprovalPlan.PathSubjects {
		paths = append(paths, filepath.Base(subject.Path))
	}
	slices.Sort(paths)
	if !slices.Equal(paths, []string{"three", "two"}) {
		t.Errorf("the second card asks about %v", paths)
	}
}

type declinedBeforeCheckpoints struct {
	*controllablePendingCheckpoints
}

func (declinedBeforeCheckpoints) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return true, nil
}

func TestPathDeclinedBeforeIsReportedWithoutAnotherCard(t *testing.T) {
	broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
	broker.Checkpoints = declinedBeforeCheckpoints{cp}
	target := filepath.Join(outsideDir, "out.bin")
	got := broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-1"))
	want := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessDeclined}}
	if !slices.Equal(got, want) || cp.count() != 0 {
		t.Fatalf("answers = %+v with %d cards, want %+v and none", got, cp.count(), want)
	}
}

func TestTransientPollErrorKeepsCardRegisteredAcrossWaiters(t *testing.T) {
	t.Run("post_refusal_review", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		target := filepath.Join(outsideDir, "out.bin")
		cp.mu.Lock()
		cp.transientErr = sessionRealSQLiteBusyError(t)
		cp.pollErrors["cp-1"] = 1
		cp.mu.Unlock()

		done := make(chan []confine.AccessReview, 2)
		go func() {
			done <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-1"))
		}()
		testutil.WaitFor(t, "owner polls cp-1 through transient error", func() bool { return cp.pollCount("cp-1") >= 2 })
		polled := cp.pollCount("cp-1")
		go func() {
			done <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-2"))
		}()
		testutil.WaitFor(t, "second call joins cp-1", func() bool { return cp.pollCount("cp-1") > polled+1 })
		if cp.count() != 1 {
			t.Fatalf("transient read failure opened %d cards, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		want := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessApproved}}
		for range 2 {
			if got := <-done; !slices.Equal(got, want) {
				t.Fatalf("answers = %+v, want %+v", got, want)
			}
		}
		if cp.count() != 1 {
			t.Fatalf("total cards = %d, want 1", cp.count())
		}
	})

	t.Run("pre_run_ask", func(t *testing.T) {
		cp := newControllablePendingCheckpoints()
		rt := approvalstate.NewSandboxPathGrantRuntime()
		cp.mu.Lock()
		cp.transientErr = sessionRealSQLiteBusyError(t)
		cp.pollErrors["cp-1"] = 1
		cp.mu.Unlock()

		sharedKey, err := approvalstate.WritePathAskKey("/tmp/shared-root")
		testutil.FailErr(t, "WritePathAskKey", err)
		mkReq := func(callID string) sandboxAskRequest {
			return sandboxAskRequest{
				Gate: rt, Checkpoints: cp, InvokingSessionID: "sess-1",
				Key: sharedKey, ToolCallID: callID, ReservationID: callID,
				ProjectID: "proj-1", Tool: "write_root", AskFamily: authzledger.AskFamilyWriteRoot,
				CheckpointLabel:   "write-root",
				AlreadyAuthorized: func() bool { return false },
				BuildCard: func() (sandboxAskCard, error) {
					return sandboxAskCard{
						Title: "Shared pre-run ask",
						Plan:  &hitl.ApprovalPlan{Options: []hitl.ApprovalOption{{ID: "chat", Rung: hitl.ApprovalRungChat}}},
					}, nil
				},
			}
		}

		done := make(chan sandboxAskResolution, 2)
		ask := func(callID string) {
			res, err := awaitSandboxAsk(t.Context(), mkReq(callID))
			if err != nil {
				t.Errorf("%s awaitSandboxAsk error: %v", callID, err)
			}
			done <- res
		}
		go ask("call-1")
		testutil.WaitFor(t, "pre-run owner polls cp-1 through transient error", func() bool { return cp.pollCount("cp-1") >= 2 })
		polled := cp.pollCount("cp-1")
		go ask("call-2")
		testutil.WaitFor(t, "second pre-run call joins cp-1", func() bool { return cp.pollCount("cp-1") > polled+1 })
		if cp.count() != 1 {
			t.Fatalf("transient read failure opened %d cards, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		for range 2 {
			if res := <-done; !res.Authorized {
				t.Fatalf("awaitSandboxAsk = %+v, want Authorized=true", res)
			}
		}
		if cp.count() != 1 {
			t.Fatalf("total cards = %d, want 1", cp.count())
		}
	})
}

func TestStoppedCallPreservesOpenCardRegistrationAndReportsPending(t *testing.T) {
	t.Run("open_card_stays_registered_for_next_call", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		target := filepath.Join(outsideDir, "out.bin")

		ctx1, cancel1 := context.WithCancel(t.Context())
		done1 := make(chan []confine.AccessReview, 1)
		go func() {
			done1 <- broker.ReviewPathRefusals(ctx1, awaitedWriteReview(projectDir, target, "call-1"))
		}()
		testutil.WaitFor(t, "first call waits on cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
		cancel1()
		got1 := <-done1
		wantPending := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessPending}}
		if !slices.Equal(got1, wantPending) {
			t.Fatalf("stopped call answers = %+v, want %+v", got1, wantPending)
		}

		// The card is still open in the store, so a new call joins cp-1 instead of opening cp-2.
		done2 := make(chan []confine.AccessReview, 1)
		polled := cp.pollCount("cp-1")
		go func() {
			done2 <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-2"))
		}()
		testutil.WaitFor(t, "next call joins still-open cp-1", func() bool { return cp.pollCount("cp-1") > polled+1 })
		if cp.count() != 1 {
			t.Fatalf("next call opened %d cards while cp-1 stayed open, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		wantApproved := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessApproved}}
		if got2 := <-done2; !slices.Equal(got2, wantApproved) {
			t.Fatalf("second call answers = %+v, want %+v", got2, wantApproved)
		}
	})

	t.Run("canceled_card_is_replaced_by_next_call", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		target := filepath.Join(outsideDir, "out.bin")

		ctx1, cancel1 := context.WithCancel(t.Context())
		done1 := make(chan []confine.AccessReview, 1)
		go func() {
			done1 <- broker.ReviewPathRefusals(ctx1, awaitedWriteReview(projectDir, target, "call-1"))
		}()
		testutil.WaitFor(t, "first call waits on cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
		cancel1()
		<-done1

		// When stopping also cancels the card in the store, the next call reads that end and opens cp-2.
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status:     api.CheckpointStatusRejected,
			ResolvedBy: "stopped",
		})
		done2 := make(chan []confine.AccessReview, 1)
		go func() {
			done2 <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-2"))
		}()
		testutil.WaitFor(t, "next call opens cp-2 after cp-1 canceled", func() bool { return cp.count() >= 2 })
		cp.resolve("cp-2", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved,
			Result: &hitl.DecisionResult{Approved: true},
		})
		wantApproved := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessApproved}}
		if got2 := <-done2; !slices.Equal(got2, wantApproved) {
			t.Fatalf("second call answers = %+v, want %+v", got2, wantApproved)
		}
	})
}

func TestPathRefusalReviewReportsPendingOnlyWhenCardIsReadAsPending(t *testing.T) {
	t.Run("resumption_failure_after_person_answered_is_not_pending", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			answer *hitl.CheckpointResponse
		}{
			{"approved", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}}},
			{"declined", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman, Result: &hitl.DecisionResult{Approved: false}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
				target := filepath.Join(outsideDir, "out.bin")
				ctx := hitl.WithCheckpointExecution(t.Context(), func(context.Context, string) (func(context.Context) error, error) {
					return func(context.Context) error {
						return errors.New("execution slot unavailable")
					}, nil
				})
				done := make(chan []confine.AccessReview, 1)
				go func() {
					done <- broker.ReviewPathRefusals(ctx, awaitedWriteReview(projectDir, target, "call-1"))
				}()
				testutil.WaitFor(t, "call waits on cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
				cp.resolve("cp-1", tc.answer)
				got := <-done
				if len(got) != 0 {
					t.Fatalf("resumption failure after %s returned %+v, want none (not pending, not answered)", tc.name, got)
				}
			})
		}
	})

	t.Run("closed_store_ends_immediately_and_is_not_pending_or_declined", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		target := filepath.Join(outsideDir, "out.bin")
		cp.mu.Lock()
		cp.permanentErrs["cp-1"] = db.ErrDatabaseClosed
		cp.mu.Unlock()

		got := broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-1"))
		if len(got) != 0 {
			t.Fatalf("closed store returned %+v, want none (not pending, not declined)", got)
		}
		if polls := cp.pollCount("cp-1"); polls != 1 {
			t.Fatalf("polls = %d, want 1", polls)
		}
	})

	t.Run("canceled_wait_on_already_closed_card_is_not_pending", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		target := filepath.Join(outsideDir, "out.bin")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan []confine.AccessReview, 1)
		go func() {
			done <- broker.ReviewPathRefusals(ctx, awaitedWriteReview(projectDir, target, "call-1"))
		}()
		testutil.WaitFor(t, "call waits on cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
		cp.resolve("cp-1", &hitl.CheckpointResponse{
			Status:     api.CheckpointStatusRejected,
			ResolvedBy: "stopped",
		})
		cancel()
		got := <-done
		if len(got) != 0 {
			t.Fatalf("canceled wait on closed card returned %+v, want none (not pending)", got)
		}
	})
}

func TestDetachedCardSharesAnswerWithPreRunAndFinishedWaiters(t *testing.T) {
	broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
	target := filepath.Join(outsideDir, "out.bin")

	// Call 1 (detached): opens the shareable card without waiting.
	detached := awaitedWriteReview(projectDir, target, "call-detached")
	detached.Await = false
	broker.ReviewPathRefusals(t.Context(), detached)
	if cp.count() != 1 {
		t.Fatalf("detached call opened %d cards, want 1", cp.count())
	}

	// Call 2 (pre-run ask): waits on cp-1 while holding an active ask for the key.
	preRunDone := make(chan command.SandboxWriteRootResult, 1)
	go func() {
		res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
			SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-prerun",
			ProjectDir: projectDir, ToolName: "command", Command: "build",
			ProposedWriteRoot: target,
		})
		if err != nil {
			t.Errorf("Authorize error: %v", err)
		}
		preRunDone <- res
	}()
	testutil.WaitFor(t, "pre-run ask joins cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })

	// Call 3 (finished foreground command): finishes while Call 2 is waiting and joins cp-1.
	finishedDone := make(chan []confine.AccessReview, 1)
	polled := cp.pollCount("cp-1")
	go func() {
		finishedDone <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-finished"))
	}()
	testutil.WaitFor(t, "finished call joins cp-1 alongside pre-run ask", func() bool { return cp.pollCount("cp-1") > polled+1 })
	if cp.count() != 1 {
		t.Fatalf("three calls for the same path opened %d cards, want 1", cp.count())
	}

	cp.resolve("cp-1", &hitl.CheckpointResponse{
		Status: api.CheckpointStatusApproved,
		Result: &hitl.DecisionResult{Approved: true},
	})
	if res := <-preRunDone; !res.Authorized || res.Denied {
		t.Fatalf("pre-run ask result = %+v, want Authorized=true", res)
	}
	wantReviews := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessApproved}}
	if got := <-finishedDone; !slices.Equal(got, wantReviews) {
		t.Fatalf("finished call answers = %+v, want %+v", got, wantReviews)
	}
	if cp.count() != 1 {
		t.Fatalf("total cards = %d, want 1", cp.count())
	}
}

func newOverlapBrokerWithAuthority(t *testing.T) (*WriteRootCheckpointBroker, *controllablePendingCheckpoints, *settings.RuleApprovalGate, string, string) {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(authority.Close)
	rt := approvalstate.NewSandboxPathGrantRuntime()
	rt.SetPathGrantsSource(authority.PathGrants, pathgrant.AccessWrite)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(authority.PathGrants, pathgrant.AccessRead)
	cp := newControllablePendingCheckpoints()
	projectDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project dir", err)
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside dir", err)
	broker := &WriteRootCheckpointBroker{Store: testutil.StandaloneChats{}, Checkpoints: cp, Runtime: rt, ReadRuntime: readRT, Authority: authority}
	return broker, cp, authority, projectDir, outsideDir
}

func applyChatGrantFromRequest(t *testing.T, auth *settings.RuleApprovalGate, req hitl.CheckpointRequest) string {
	t.Helper()
	opt, ok := req.ApprovalPlan.Option(req.ApprovalPlan.RecommendedOptionID)
	if !ok {
		t.Fatalf("missing recommended option on cp-1")
	}
	for _, delta := range opt.Authority {
		if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil {
			grant := *delta.Grant
			grant.GrantedByPersonID = testutil.HostOwner().ID
			_, err := auth.ApplyGrant(grant)
			testutil.FailErr(t, "apply chat grant", err)
		}
	}
	return opt.ID
}

type singleUseOverlapCase struct {
	name           string
	resolveCall1   func(t *testing.T, cp *controllablePendingCheckpoints, auth *settings.RuleApprovalGate, req hitl.CheckpointRequest, cancel1 context.CancelFunc)
	wantSecondCard bool
	wantAnswer     confine.AccessReviewAnswer
	wantChatGrant  bool
}

func runSingleUseOverlapCase(t *testing.T, tc singleUseOverlapCase) {
	t.Helper()
	broker, cp, auth, projectDir, outsideDir := newOverlapBrokerWithAuthority(t)
	target := filepath.Join(outsideDir, "out.bin")

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	call1Done := make(chan command.SandboxWriteRootResult, 1)
	go func() {
		res, _ := broker.Authorize(ctx1, command.SandboxWriteRootAsk{
			SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-1",
			ProjectDir: projectDir, ToolName: "command", Command: "build",
			ProposedWriteRoot: target,
		})
		call1Done <- res
	}()
	testutil.WaitFor(t, "call-1 opens cp-1 with single-use option", func() bool { return cp.pollCount("cp-1") >= 1 })

	detached := awaitedWriteReview(projectDir, target, "call-detached")
	detached.Await = false
	if got := broker.ReviewPathRefusals(t.Context(), detached); len(got) != 0 {
		t.Fatalf("detached call returned %+v, want none", got)
	}
	if cp.count() != 1 {
		t.Fatalf("detached call opened %d cards, want 1", cp.count())
	}

	call2Done := make(chan []confine.AccessReview, 1)
	go func() {
		call2Done <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-2"))
	}()
	testutil.WaitFor(t, "call-1 still owns the sole card", func() bool { return cp.pollCount("cp-1") >= 2 })
	select {
	case got := <-call2Done:
		t.Fatalf("awaited call-2 returned early while call-1 was still asking: %+v", got)
	default:
	}
	if cp.count() != 1 {
		t.Fatalf("call-2 opened a second card before call-1 ended: %d", cp.count())
	}

	cp.mu.Lock()
	req1 := cp.requests[0]
	cp.mu.Unlock()
	tc.resolveCall1(t, cp, auth, req1, cancel1)
	<-call1Done

	if tc.wantSecondCard {
		testutil.WaitFor(t, "call-2 opens its own cp-2", func() bool { return cp.count() >= 2 && cp.pollCount("cp-2") >= 1 })
		if grants := auth.PathGrants("sess-1", "proj-1"); len(grants) != 0 {
			t.Fatalf("unauthorized chat grant installed before cp-2 was answered: %+v", grants)
		}
		if tc.wantAnswer == confine.AccessApproved {
			cp.resolve("cp-2", &hitl.CheckpointResponse{
				Status: api.CheckpointStatusApproved,
				Result: &hitl.DecisionResult{Approved: true},
			})
		} else {
			cp.resolve("cp-2", &hitl.CheckpointResponse{
				Status:     api.CheckpointStatusRejected,
				ResolvedBy: authzledger.ResolvedByHuman,
				Result:     &hitl.DecisionResult{Approved: false},
			})
		}
	}

	want := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: tc.wantAnswer}}
	if got := <-call2Done; !slices.Equal(got, want) {
		t.Fatalf("call-2 answers = %+v, want %+v", got, want)
	}
	wantCards := 1
	if tc.wantSecondCard {
		wantCards = 2
	}
	if cp.count() != wantCards {
		t.Fatalf("total cards = %d, want %d", cp.count(), wantCards)
	}
	if hasGrant := len(auth.PathGrants("sess-1", "proj-1")) > 0; hasGrant != tc.wantChatGrant {
		t.Fatalf("chat write grant installed = %v, want %v", hasGrant, tc.wantChatGrant)
	}
}

func TestAwaitedPathRefusalReviewWaitsForActiveSingleUseAsk(t *testing.T) {
	cases := []singleUseOverlapCase{
		{
			name: "allow_once",
			resolveCall1: func(_ *testing.T, cp *controllablePendingCheckpoints, _ *settings.RuleApprovalGate, _ hitl.CheckpointRequest, _ context.CancelFunc) {
				cp.resolve("cp-1", &hitl.CheckpointResponse{
					Status: api.CheckpointStatusApproved,
					Result: &hitl.DecisionResult{Approved: true, OptionID: "path_access_once"},
				})
			},
			wantSecondCard: true, wantAnswer: confine.AccessApproved, wantChatGrant: false,
		},
		{
			name: "allow_for_chat",
			resolveCall1: func(t *testing.T, cp *controllablePendingCheckpoints, auth *settings.RuleApprovalGate, req hitl.CheckpointRequest, _ context.CancelFunc) {
				optID := applyChatGrantFromRequest(t, auth, req)
				cp.resolve("cp-1", &hitl.CheckpointResponse{
					Status: api.CheckpointStatusApproved,
					Result: &hitl.DecisionResult{Approved: true, OptionID: optID},
				})
			},
			wantSecondCard: false, wantAnswer: confine.AccessApproved, wantChatGrant: true,
		},
		{
			name: "declined",
			resolveCall1: func(_ *testing.T, cp *controllablePendingCheckpoints, _ *settings.RuleApprovalGate, req hitl.CheckpointRequest, _ context.CancelFunc) {
				cp.mu.Lock()
				for _, k := range req.ReviewKeys {
					cp.suppressed[k] = true
				}
				cp.mu.Unlock()
				cp.resolve("cp-1", &hitl.CheckpointResponse{
					Status:     api.CheckpointStatusRejected,
					ResolvedBy: authzledger.ResolvedByHuman,
					Result:     &hitl.DecisionResult{Approved: false},
				})
			},
			wantSecondCard: false, wantAnswer: confine.AccessDeclined, wantChatGrant: false,
		},
		{
			name: "expired",
			resolveCall1: func(_ *testing.T, cp *controllablePendingCheckpoints, _ *settings.RuleApprovalGate, _ hitl.CheckpointRequest, _ context.CancelFunc) {
				cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusExpired})
			},
			wantSecondCard: true, wantAnswer: confine.AccessDeclined, wantChatGrant: false,
		},
		{
			name: "call_1_canceled",
			resolveCall1: func(_ *testing.T, _ *controllablePendingCheckpoints, _ *settings.RuleApprovalGate, _ hitl.CheckpointRequest, cancel1 context.CancelFunc) {
				cancel1()
			},
			wantSecondCard: true, wantAnswer: confine.AccessApproved, wantChatGrant: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runSingleUseOverlapCase(t, tc) })
	}
}

func TestPathRefusalReviewDistinguishesGrantDuringRunFromAlreadyOpen(t *testing.T) {
	t.Run("granted_during_run_after_asking_call_ended", func(t *testing.T) {
		broker, cp, auth, projectDir, outsideDir := newOverlapBrokerWithAuthority(t)
		target := filepath.Join(outsideDir, "out.bin")

		// Run started without a grant for target, so the kernel refusal routes to RecoverWriteRoot.
		runBoundary := confine.BoundaryOf(&confine.Confinement{
			Roots:   []string{projectDir},
			Network: confine.NetworkDeny,
		})
		refusal := runBoundary.Filesystem.RouteRefusal("file-write-create", target)
		if refusal.Recovery != confine.RecoverWriteRoot {
			t.Fatalf("refusal recovery = %q, want %q", refusal.Recovery, confine.RecoverWriteRoot)
		}

		// Another call got target granted for the chat and already finished before this run ended.
		grant := autoPathChatGrant(hitl.ProposedAction{
			Scope: hitl.ActionScope{SessionID: "sess-1", RootSessionID: "sess-1", ProjectID: "proj-1", ProjectDir: projectDir},
		}, target, pathgrant.AccessWrite, false)
		grant.GrantedByPersonID = testutil.HostOwner().ID
		_, err := auth.ApplyGrant(grant)
		testutil.FailErr(t, "apply chat grant during run", err)

		in := awaitedWriteReview(projectDir, target, "long-call")
		in.Observation.Refusals = confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{refusal}}
		in.Observation = confinetest.Judged(in.Observation)
		got := broker.ReviewPathRefusals(t.Context(), in)
		want := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: confine.AccessApproved}}
		if !slices.Equal(got, want) {
			t.Fatalf("answers = %+v, want %+v", got, want)
		}
		if cp.count() != 0 {
			t.Fatalf("cards opened = %d, want 0", cp.count())
		}
	})

	t.Run("open_before_run_and_refused_anyway", func(t *testing.T) {
		broker, cp, auth, projectDir, outsideDir := newOverlapBrokerWithAuthority(t)
		target := filepath.Join(outsideDir, "out.bin")

		// Target was already granted before the run started and included in the run's confinement.
		grant := autoPathChatGrant(hitl.ProposedAction{
			Scope: hitl.ActionScope{SessionID: "sess-1", RootSessionID: "sess-1", ProjectID: "proj-1", ProjectDir: projectDir},
		}, target, pathgrant.AccessWrite, false)
		grant.GrantedByPersonID = testutil.HostOwner().ID
		_, err := auth.ApplyGrant(grant)
		testutil.FailErr(t, "apply chat grant before run", err)

		runBoundary := confine.BoundaryOf(&confine.Confinement{
			Roots:             []string{projectDir},
			GrantedWriteRoots: []string{outsideDir},
			Network:           confine.NetworkDeny,
		})
		refusal := runBoundary.Filesystem.RouteRefusal("file-write-create", target)
		if refusal.Recovery != confine.RecoverNone {
			t.Fatalf("already-open refusal recovery = %q, want %q", refusal.Recovery, confine.RecoverNone)
		}

		in := awaitedWriteReview(projectDir, target, "long-call-already-open")
		in.Observation.Refusals = confine.SandboxRefusals{Refusals: []confine.SandboxRefusal{refusal}}
		in.Observation = confinetest.Judged(in.Observation)
		if got := broker.ReviewPathRefusals(t.Context(), in); len(got) != 0 {
			t.Fatalf("already-open path reported %+v, want none (not approved)", got)
		}
		if cp.count() != 0 {
			t.Fatalf("cards opened = %d, want 0", cp.count())
		}
	})
}

func applyWriteDecisionBetweenPrepareAndPublish(t *testing.T, auth *settings.RuleApprovalGate, cp *controllablePendingCheckpoints, projectDir, target string, approve bool) {
	t.Helper()
	if approve {
		grant := autoPathChatGrant(hitl.ProposedAction{
			Scope: hitl.ActionScope{SessionID: "sess-1", RootSessionID: "sess-1", ProjectID: "proj-1", ProjectDir: projectDir},
		}, target, pathgrant.AccessWrite, false)
		grant.GrantedByPersonID = testutil.HostOwner().ID
		_, err := auth.ApplyGrant(grant)
		testutil.FailErr(t, "apply chat grant", err)
		return
	}
	cp.mu.Lock()
	cp.suppressed["sandbox:"+authzledger.AskFamilyWriteRoot+":"+pathgrant.Canonical(target)] = true
	cp.mu.Unlock()
}

func TestDecisionBetweenPrepareAndPublishOpensNoSecondCard(t *testing.T) {
	for _, approve := range []bool{true, false} {
		label := "declined"
		wantReview := confine.AccessDeclined
		if approve {
			label = "approved"
			wantReview = confine.AccessApproved
		}

		t.Run("post_refusal_single_path/"+label, func(t *testing.T) {
			broker, cp, auth, projectDir, outsideDir := newOverlapBrokerWithAuthority(t)
			target := filepath.Join(outsideDir, "single.bin")
			key, err := approvalstate.WritePathAskKey(target)
			testutil.FailErr(t, "WritePathAskKey", err)

			unlock, err := broker.Runtime.LockPublish("sess-1", key)
			testutil.FailErr(t, "LockPublish", err)
			done := make(chan []confine.AccessReview, 1)
			go func() {
				done <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, target, "call-single"))
			}()
			testutil.WaitFor(t, "prepare completed before LockPublish", func() bool { return cp.suppressedCheckCount() >= 1 })
			applyWriteDecisionBetweenPrepareAndPublish(t, auth, cp, projectDir, target, approve)
			unlock()

			got := <-done
			want := []confine.AccessReview{{Access: confine.AccessWrite, Path: target, Answer: wantReview}}
			if !slices.Equal(got, want) {
				t.Fatalf("answers = %+v, want %+v", got, want)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards after decision arrived before publish, want 0", cp.count())
			}
		})

		t.Run("post_refusal_multi_path/"+label, func(t *testing.T) {
			broker, cp, auth, projectDir, outsideDir := newOverlapBrokerWithAuthority(t)
			targetA := filepath.Join(outsideDir, "a.bin")
			targetB := filepath.Join(outsideDir, "b.bin")
			keyA, err := approvalstate.WritePathAskKey(targetA)
			testutil.FailErr(t, "WritePathAskKey A", err)

			unlockA, err := broker.Runtime.LockPublish("sess-1", keyA)
			testutil.FailErr(t, "LockPublish A", err)
			in := awaitedWriteReview(projectDir, targetA, "call-multi")
			in.Observation.Refusals.Refusals = append(in.Observation.Refusals.Refusals, confine.SandboxRefusal{
				Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
				Recovery: confine.RecoverWriteRoot, Target: targetB, Count: 1,
			})
			in.Observation = confinetest.Judged(in.Observation)
			done := make(chan []confine.AccessReview, 1)
			go func() { done <- broker.ReviewPathRefusals(t.Context(), in) }()
			testutil.WaitFor(t, "multi-path prepare completed before LockPublish", func() bool { return cp.suppressedCheckCount() >= 2 })
			applyWriteDecisionBetweenPrepareAndPublish(t, auth, cp, projectDir, targetA, approve)
			applyWriteDecisionBetweenPrepareAndPublish(t, auth, cp, projectDir, targetB, approve)
			unlockA()

			got := <-done
			want := []confine.AccessReview{
				{Access: confine.AccessWrite, Path: targetA, Answer: wantReview},
				{Access: confine.AccessWrite, Path: targetB, Answer: wantReview},
			}
			if !slices.Equal(got, want) {
				t.Fatalf("answers = %+v, want %+v", got, want)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards after multi-path decision arrived before publish, want 0", cp.count())
			}
		})

		t.Run("pre_run_authorize/"+label, func(t *testing.T) {
			broker, cp, auth, projectDir, outsideDir := newOverlapBrokerWithAuthority(t)
			target := filepath.Join(outsideDir, "prerun.bin")
			key, err := approvalstate.WritePathAskKey(target)
			testutil.FailErr(t, "WritePathAskKey", err)

			unlock, err := broker.Runtime.LockPublish("sess-1", key)
			testutil.FailErr(t, "LockPublish", err)
			done := make(chan command.SandboxWriteRootResult, 1)
			go func() {
				res, err := broker.Authorize(t.Context(), command.SandboxWriteRootAsk{
					SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-prerun",
					ProjectDir: projectDir, ToolName: "command", Command: "build",
					ProposedWriteRoot: target,
				})
				if err != nil {
					t.Errorf("Authorize error: %v", err)
				}
				done <- res
			}()
			testutil.WaitFor(t, "pre-run check completed before LockPublish", func() bool { return cp.suppressedCheckCount() >= 1 })
			applyWriteDecisionBetweenPrepareAndPublish(t, auth, cp, projectDir, target, approve)
			unlock()

			res := <-done
			if approve && (!res.Authorized || res.Denied) {
				t.Fatalf("Authorize after approval = %+v, want Authorized=true", res)
			}
			if !approve && (res.Authorized || !res.Denied || res.DenialCause != isolation.PathDenialPriorUserDeclined) {
				t.Fatalf("Authorize after decline = %+v, want prior user declined", res)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards after pre-run decision arrived before publish, want 0", cp.count())
			}
		})
	}
}

func newPortDecisionBroker(t *testing.T) (*LocalNetworkCheckpointBroker, *controllablePendingCheckpoints, func(...hitl.LocalPort)) {
	t.Helper()
	cp := newControllablePendingCheckpoints()
	var mu sync.Mutex
	var grants []hitl.LocalPort
	source := func(session, _ string) []hitl.LocalPort {
		if session != "sess-1" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]hitl.LocalPort(nil), grants...)
	}
	listen := approvalstate.NewSandboxPortGrantRuntime()
	listen.SetPortGrantsSource(source, approvalstate.PortDirectionListen)
	loopback := approvalstate.NewSandboxPortGrantRuntime()
	loopback.SetPortGrantsSource(source, approvalstate.PortDirectionConnect)
	broker := &LocalNetworkCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: cp,
		Listen:      listen,
		Loopback:    loopback,
		Posture:     func(string) gate.Posture { return gate.PostureStrict },
	}
	addGrants := func(items ...hitl.LocalPort) {
		mu.Lock()
		grants = append(grants, items...)
		mu.Unlock()
	}
	return broker, cp, addGrants
}

func TestDecisionBetweenPrepareAndPublishPorts(t *testing.T) {
	for _, approve := range []bool{true, false} {
		label := "declined"
		if approve {
			label = "approved"
		}

		t.Run("local_listen/"+label, func(t *testing.T) {
			broker, cp, addGrants := newPortDecisionBroker(t)
			key, err := approvalstate.PortAskKey(listenAxisKey)
			testutil.FailErr(t, "PortAskKey listen", err)
			unlock, err := broker.Listen.LockPublish("sess-1", key)
			testutil.FailErr(t, "LockPublish listen", err)

			done := make(chan tools.LocalListenResult, 1)
			go func() {
				res, askErr := broker.AwaitListen(t.Context(), tools.LocalListenAsk{
					SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-listen",
					ProjectDir: t.TempDir(), ToolName: "command", Command: "serve", Ports: []uint16{8080},
				})
				if askErr != nil {
					t.Errorf("AwaitListen error: %v", askErr)
				}
				done <- res
			}()
			testutil.WaitFor(t, "listen prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
			if approve {
				addGrants(hitl.LocalPort{Port: 8080, Listen: true})
			} else {
				cp.mu.Lock()
				cp.suppressed[key.ReviewKey(authzledger.AskFamilyLocalListen)] = true
				cp.mu.Unlock()
			}
			unlock()

			res := <-done
			if approve && (!res.Authorized || res.Denied) {
				t.Fatalf("AwaitListen after approval = %+v, want Authorized=true", res)
			}
			if !approve && (res.Authorized || !res.Denied || res.DenialCause != isolation.PathDenialPriorUserDeclined) {
				t.Fatalf("AwaitListen after decline = %+v, want prior user declined", res)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards, want 0", cp.count())
			}
		})

		t.Run("loopback_connect/"+label, func(t *testing.T) {
			broker, cp, addGrants := newPortDecisionBroker(t)
			key, err := approvalstate.PortAskKey(loopbackAxisKey)
			testutil.FailErr(t, "PortAskKey loopback", err)
			unlock, err := broker.Loopback.LockPublish("sess-1", key)
			testutil.FailErr(t, "LockPublish loopback", err)

			done := make(chan tools.LoopbackConnectResult, 1)
			go func() {
				res, askErr := broker.AwaitLoopback(t.Context(), tools.LoopbackConnectAsk{
					SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-loopback",
					ProjectDir: t.TempDir(), ToolName: "command", Command: "curl", Ports: []uint16{8081},
				})
				if askErr != nil {
					t.Errorf("AwaitLoopback error: %v", askErr)
				}
				done <- res
			}()
			testutil.WaitFor(t, "loopback prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
			if approve {
				addGrants(hitl.LocalPort{Port: 8081, Connect: true})
			} else {
				cp.mu.Lock()
				cp.suppressed[key.ReviewKey(authzledger.AskFamilyLoopbackConnect)] = true
				cp.mu.Unlock()
			}
			unlock()

			res := <-done
			if approve && (!res.Authorized || res.Denied) {
				t.Fatalf("AwaitLoopback after approval = %+v, want Authorized=true", res)
			}
			if !approve && (res.Authorized || !res.Denied || res.DenialCause != isolation.PathDenialPriorUserDeclined) {
				t.Fatalf("AwaitLoopback after decline = %+v, want prior user declined", res)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards, want 0", cp.count())
			}
		})

		t.Run("local_network/"+label, func(t *testing.T) {
			broker, cp, addGrants := newPortDecisionBroker(t)
			key, err := approvalstate.PortAskKey(localNetworkAxisKey)
			testutil.FailErr(t, "PortAskKey combined", err)
			unlock, err := broker.Listen.LockPublish("sess-1", key)
			testutil.FailErr(t, "LockPublish combined", err)

			done := make(chan tools.LocalNetworkResult, 1)
			go func() {
				res, askErr := broker.AwaitCombined(t.Context(), tools.LocalNetworkAsk{
					SessionID: "sess-1", ProjectID: "proj-1", ToolCallID: "call-combined",
					ProjectDir: t.TempDir(), ToolName: "command", Command: "serve-and-check",
					ListenPorts: []uint16{8082}, ConnectPorts: []uint16{8083},
				})
				if askErr != nil {
					t.Errorf("AwaitCombined error: %v", askErr)
				}
				done <- res
			}()
			testutil.WaitFor(t, "combined prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
			if approve {
				addGrants(hitl.LocalPort{Port: 8082, Listen: true}, hitl.LocalPort{Port: 8083, Connect: true})
			} else {
				cp.mu.Lock()
				cp.suppressed[key.ReviewKey(authzledger.AskFamilyLocalListen)] = true
				cp.mu.Unlock()
			}
			unlock()

			res := <-done
			if approve && (!res.Authorized || res.Denied) {
				t.Fatalf("AwaitCombined after approval = %+v, want Authorized=true", res)
			}
			if !approve && (res.Authorized || !res.Denied || res.DenialCause != isolation.PathDenialPriorUserDeclined) {
				t.Fatalf("AwaitCombined after decline = %+v, want prior user declined", res)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards, want 0", cp.count())
			}
		})
	}
}

func TestDecisionBetweenPrepareAndPublishControlPlane(t *testing.T) {
	for _, approve := range []bool{true, false} {
		label := "declined"
		if approve {
			label = "approved"
		}

		t.Run("control_plane/"+label, func(t *testing.T) {
			broker, cp, _, projectDir, _ := newOverlapBrokerWithAuthority(t)
			stateDir := t.TempDir()
			t.Setenv("LYCAON_CONFIG_DIR", stateDir)
			target := filepath.Join(stateDir, "config.yaml")
			testutil.FailErr(t, "write control-plane fixture", os.WriteFile(target, []byte("k: v\n"), 0o600))
			binding, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, confine.ControlPlaneAccessScope{})
			testutil.FailErr(t, "CaptureControlPlaneAccess", err)
			in := controlPlaneReviewInput{
				identity:   confine.ControlPlaneInvocation{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: "call-cp", ExecutionID: "exec-cp"},
				chatID:     "sess-1",
				projectDir: projectDir,
				tool:       "command",
				command:    "cat config.yaml",
			}
			digest := hitl.GrantKey(controlPlaneAction(in, binding)).String()
			key, err := approvalstate.ControlPlaneAskKey(digest)
			testutil.FailErr(t, "ControlPlaneAskKey", err)
			unlock, err := broker.ReadRuntime.LockPublish("sess-1", key)
			testutil.FailErr(t, "LockPublish control-plane", err)

			done := make(chan controlPlaneReviewResult, 1)
			go func() {
				res, askErr := broker.reviewControlPlane(t.Context(), broker.ReadRuntime, in, binding, awaitSandboxAsk)
				if askErr != nil {
					t.Errorf("reviewControlPlane error: %v", askErr)
				}
				done <- res
			}()
			testutil.WaitFor(t, "control-plane prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
			if approve {
				_, installErr := broker.ReadRuntime.InstallControlPlaneAccess(in.identity, binding, digest, "cp-prior")
				testutil.FailErr(t, "InstallControlPlaneAccess", installErr)
			} else {
				cp.mu.Lock()
				cp.suppressed[key.ReviewKey(authzledger.AskFamilyReadPath)] = true
				cp.mu.Unlock()
			}
			unlock()

			res := <-done
			if approve && (!res.Authorized || res.Denied || res.permit == nil) {
				t.Fatalf("reviewControlPlane after approval = %+v, want Authorized=true with permit", res)
			}
			if !approve && (res.Authorized || !res.Denied || res.DenialCause != isolation.PathDenialPriorUserDeclined) {
				t.Fatalf("reviewControlPlane after decline = %+v, want prior user declined", res)
			}
			if cp.count() != 0 {
				t.Fatalf("opened %d cards, want 0", cp.count())
			}
		})
	}
}

func TestAwaitSandboxAskRequiresAlreadyAuthorizedAndValidKey(t *testing.T) {
	cp := newControllablePendingCheckpoints()
	rt := approvalstate.NewSandboxPathGrantRuntime()
	validKey, err := approvalstate.WritePathAskKey("/tmp/valid")
	testutil.FailErr(t, "WritePathAskKey", err)

	if _, err := awaitSandboxAsk(t.Context(), sandboxAskRequest{
		Gate: rt, Checkpoints: cp, InvokingSessionID: "sess-1", Key: validKey,
		CheckpointLabel: "write-root",
		BuildCard:       func() (sandboxAskCard, error) { return sandboxAskCard{}, nil },
	}); err == nil {
		t.Fatal("awaitSandboxAsk with nil AlreadyAuthorized succeeded, want error")
	}

	if _, err := awaitSandboxAsk(t.Context(), sandboxAskRequest{
		Gate: rt, Checkpoints: cp, InvokingSessionID: "sess-1", Key: approvalstate.AskKey{},
		CheckpointLabel:   "write-root",
		AlreadyAuthorized: func() bool { return false },
		BuildCard:         func() (sandboxAskCard, error) { return sandboxAskCard{}, nil },
	}); !errors.Is(err, approvalstate.ErrInvalidAskKey) {
		t.Fatalf("awaitSandboxAsk with invalid key err = %v, want ErrInvalidAskKey", err)
	}
	if cp.count() != 0 {
		t.Fatalf("invalid asks opened %d cards, want 0", cp.count())
	}
}

func awaitedCreateDirectoryReview(projectDir, target, callID string) command.PathRefusalReview {
	in := awaitedWriteReview(projectDir, target, callID)
	in.Observation.Refusals.Refusals[0].CreatesDirectory = true
	return in
}

func TestTypedAskKeysMissingFolderSymlinkAndControlPlane(t *testing.T) {
	for _, approve := range []bool{true, false} {
		label := "declined"
		wantAnswer := confine.AccessDeclined
		resp := &hitl.CheckpointResponse{
			Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman,
			Result: &hitl.DecisionResult{Approved: false},
		}
		if approve {
			label = "approved"
			wantAnswer = confine.AccessApproved
			resp = &hitl.CheckpointResponse{
				Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true},
			}
		}

		t.Run("missing_folder_concurrent_calls_share_one_card/"+label, func(t *testing.T) {
			broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
			missingDir := filepath.Join(outsideDir, "new-folder")
			done := make(chan []confine.AccessReview, 2)
			go func() {
				done <- broker.ReviewPathRefusals(t.Context(), awaitedCreateDirectoryReview(projectDir, missingDir, "mkdir-1"))
			}()
			testutil.WaitFor(t, "first missing-folder call opens cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
			polled := cp.pollCount("cp-1")
			go func() {
				done <- broker.ReviewPathRefusals(t.Context(), awaitedCreateDirectoryReview(projectDir, missingDir, "mkdir-2"))
			}()
			testutil.WaitFor(t, "second missing-folder call joins cp-1", func() bool { return cp.pollCount("cp-1") > polled+1 })
			if cp.count() != 1 {
				t.Fatalf("concurrent missing-folder calls opened %d cards, want 1", cp.count())
			}
			cp.resolve("cp-1", resp)
			want := []confine.AccessReview{{Access: confine.AccessWrite, Path: missingDir, Answer: wantAnswer}}
			for range 2 {
				if got := <-done; !slices.Equal(got, want) {
					t.Fatalf("answers = %+v, want %+v", got, want)
				}
			}
		})
	}

	t.Run("missing_folder_and_plain_write_stay_separate_cards", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		missingDir := filepath.Join(outsideDir, "separate-folder")
		doneCreate := make(chan []confine.AccessReview, 1)
		doneWrite := make(chan []confine.AccessReview, 1)
		go func() {
			doneCreate <- broker.ReviewPathRefusals(t.Context(), awaitedCreateDirectoryReview(projectDir, missingDir, "mkdir-sep"))
		}()
		testutil.WaitFor(t, "create-dir opens cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })
		go func() {
			doneWrite <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, missingDir, "write-sep"))
		}()
		testutil.WaitFor(t, "plain write opens separate cp-2", func() bool { return cp.count() >= 2 })
		if cp.count() != 2 {
			t.Fatalf("create-dir + plain write opened %d cards, want 2", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}})
		cp.resolve("cp-2", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman})
		gotCreate := <-doneCreate
		gotWrite := <-doneWrite
		if len(gotCreate) != 1 || gotCreate[0].Answer != confine.AccessApproved {
			t.Fatalf("create-dir answer = %+v, want approved", gotCreate)
		}
		if len(gotWrite) != 1 || gotWrite[0].Answer != confine.AccessDeclined {
			t.Fatalf("plain write answer = %+v, want declined", gotWrite)
		}
	})

	t.Run("symlink_two_spellings_one_card_no_deadlock", func(t *testing.T) {
		broker, cp, projectDir, outsideDir := newPendingCoalesceBroker(t)
		realDir := filepath.Join(outsideDir, "real")
		testutil.FailErr(t, "mkdir real", os.MkdirAll(realDir, 0o755))
		linkDir := filepath.Join(outsideDir, "link")
		testutil.FailErr(t, "symlink real", os.Symlink(realDir, linkDir))
		realTarget := filepath.Join(realDir, "out.bin")
		linkTarget := filepath.Join(linkDir, "out.bin")

		// One call with both spellings must deduplicate without self-deadlock and open one card.
		in := awaitedWriteReview(projectDir, realTarget, "sym-both")
		in.Observation.Refusals.Refusals = append(in.Observation.Refusals.Refusals, confine.SandboxRefusal{
			Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots,
			Recovery: confine.RecoverWriteRoot, Target: linkTarget, Count: 1,
		})
		in.Observation = confinetest.Judged(in.Observation)
		done1 := make(chan []confine.AccessReview, 1)
		go func() { done1 <- broker.ReviewPathRefusals(t.Context(), in) }()
		testutil.WaitFor(t, "symlink observation opens cp-1", func() bool { return cp.pollCount("cp-1") >= 1 })

		// A concurrent call using only the symlink spelling joins the same card.
		polled := cp.pollCount("cp-1")
		done2 := make(chan []confine.AccessReview, 1)
		go func() {
			done2 <- broker.ReviewPathRefusals(t.Context(), awaitedWriteReview(projectDir, linkTarget, "sym-link"))
		}()
		testutil.WaitFor(t, "symlink spelling joins cp-1", func() bool { return cp.pollCount("cp-1") > polled+1 })
		if cp.count() != 1 {
			t.Fatalf("two spellings opened %d cards, want 1", cp.count())
		}
		cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}})
		if got1 := <-done1; len(got1) != 1 || got1[0].Answer != confine.AccessApproved {
			t.Fatalf("combined spelling answer = %+v, want 1 approved", got1)
		}
		if got2 := <-done2; len(got2) != 1 || got2[0].Answer != confine.AccessApproved {
			t.Fatalf("symlink call answer = %+v, want 1 approved", got2)
		}
	})

	t.Run("control_plane_concurrent_calls_do_not_share_card", func(t *testing.T) {
		broker, cp, _, projectDir, _ := newOverlapBrokerWithAuthority(t)
		stateDir := t.TempDir()
		t.Setenv("LYCAON_CONFIG_DIR", stateDir)
		target := filepath.Join(stateDir, "host-config.yaml")
		testutil.FailErr(t, "write control-plane fixture", os.WriteFile(target, []byte("k: v\n"), 0o600))
		binding, err := confine.CaptureControlPlaneAccess(target, confine.AccessRead, confine.ControlPlaneAccessScope{})
		testutil.FailErr(t, "CaptureControlPlaneAccess", err)
		mkInput := func(callID string) controlPlaneReviewInput {
			return controlPlaneReviewInput{
				identity:   confine.ControlPlaneInvocation{ProjectID: "proj-1", SessionID: "sess-1", ToolCallID: callID, ExecutionID: "exec-" + callID},
				chatID:     "sess-1",
				projectDir: projectDir,
				tool:       "command",
				command:    "cat host-config.yaml",
			}
		}
		done1 := make(chan controlPlaneReviewResult, 1)
		done2 := make(chan controlPlaneReviewResult, 1)
		go func() {
			res, err := broker.reviewControlPlane(t.Context(), broker.ReadRuntime, mkInput("cp-call-1"), binding, awaitSandboxAsk)
			if err != nil {
				t.Errorf("call-1 error: %v", err)
			}
			done1 <- res
		}()
		testutil.WaitFor(t, "first control-plane call opens cp-1", func() bool { return cp.count() >= 1 })
		go func() {
			res, err := broker.reviewControlPlane(t.Context(), broker.ReadRuntime, mkInput("cp-call-2"), binding, awaitSandboxAsk)
			if err != nil {
				t.Errorf("call-2 error: %v", err)
			}
			done2 <- res
		}()
		testutil.WaitFor(t, "second control-plane call opens separate cp-2", func() bool { return cp.count() >= 2 })
		if cp.count() != 2 {
			t.Fatalf("control-plane concurrent calls opened %d cards, want 2 (no card sharing for single-call permits)", cp.count())
		}
		in1 := mkInput("cp-call-1")
		_, installErr := broker.ReadRuntime.InstallControlPlaneAccess(in1.identity, binding, hitl.GrantKey(controlPlaneAction(in1, binding)).String(), "cp-1")
		testutil.FailErr(t, "InstallControlPlaneAccess", installErr)
		cp.resolve("cp-1", &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true}})
		cp.resolve("cp-2", &hitl.CheckpointResponse{Status: api.CheckpointStatusRejected, ResolvedBy: authzledger.ResolvedByHuman})
		if res1 := <-done1; !res1.Authorized || res1.permit == nil {
			t.Fatalf("call-1 = %+v, want Authorized=true with permit", res1)
		}
		if res2 := <-done2; res2.Authorized || !res2.Denied {
			t.Fatalf("call-2 = %+v, want Denied=true", res2)
		}
	})
}

func testSecretPermissionForSession(sessionID, projectID string) *hitl.SecretPermission {
	perm := sandboxServicePermission()
	for i := range perm.Offers {
		perm.Offers[i].Grant.ChatSessionID = sessionID
		perm.Offers[i].Grant.ProjectID = projectID
	}
	return perm
}

func TestPortGrantBetweenPrepareAndPublishNeverApprovesSecret(t *testing.T) {
	perm := testSecretPermissionForSession("sess-1", "proj-1")

	t.Run("local_listen_with_secret", func(t *testing.T) {
		broker, cp, addGrants := newPortDecisionBroker(t)
		key, err := approvalstate.PortAskKey(perm.Key(listenAxisKey))
		testutil.FailErr(t, "PortAskKey listen", err)
		unlock, err := broker.Listen.LockPublish("sess-1", key)
		testutil.FailErr(t, "LockPublish listen", err)

		done := make(chan tools.LocalListenResult, 1)
		go func() {
			res, askErr := broker.AwaitListen(t.Context(), tools.LocalListenAsk{
				SecretPermission: perm,
				SessionID:        "sess-1", ProjectID: "proj-1", ToolCallID: "call-listen-sec",
				ProjectDir: t.TempDir(), ToolName: "command", Command: "serve", Ports: []uint16{8080},
			})
			if askErr != nil {
				t.Errorf("AwaitListen error: %v", askErr)
			}
			done <- res
		}()
		testutil.WaitFor(t, "listen prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
		addGrants(hitl.LocalPort{Port: 8080, Listen: true})
		unlock()

		res := <-done
		if !res.Authorized || res.SecretApproved || res.Raised || !slices.Equal(res.Ports, []uint16{8080}) || cp.count() != 0 {
			t.Fatalf("AwaitListen = %+v (cards=%d), want Authorized=true SecretApproved=false Raised=false Ports=[8080] cards=0", res, cp.count())
		}
	})

	t.Run("loopback_connect_with_secret", func(t *testing.T) {
		broker, cp, addGrants := newPortDecisionBroker(t)
		key, err := approvalstate.PortAskKey(perm.Key(loopbackAxisKey))
		testutil.FailErr(t, "PortAskKey loopback", err)
		unlock, err := broker.Loopback.LockPublish("sess-1", key)
		testutil.FailErr(t, "LockPublish loopback", err)

		done := make(chan tools.LoopbackConnectResult, 1)
		go func() {
			res, askErr := broker.AwaitLoopback(t.Context(), tools.LoopbackConnectAsk{
				SecretPermission: perm,
				SessionID:        "sess-1", ProjectID: "proj-1", ToolCallID: "call-loopback-sec",
				ProjectDir: t.TempDir(), ToolName: "command", Command: "curl", Ports: []uint16{8081},
			})
			if askErr != nil {
				t.Errorf("AwaitLoopback error: %v", askErr)
			}
			done <- res
		}()
		testutil.WaitFor(t, "loopback prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
		addGrants(hitl.LocalPort{Port: 8081, Connect: true})
		unlock()

		res := <-done
		if !res.Authorized || res.SecretApproved || res.Raised || !slices.Equal(res.Ports, []uint16{8081}) || cp.count() != 0 {
			t.Fatalf("AwaitLoopback = %+v (cards=%d), want Authorized=true SecretApproved=false Raised=false Ports=[8081] cards=0", res, cp.count())
		}
	})

	t.Run("local_network_with_secret", func(t *testing.T) {
		broker, cp, addGrants := newPortDecisionBroker(t)
		key, err := approvalstate.PortAskKey(perm.Key(localNetworkAxisKey))
		testutil.FailErr(t, "PortAskKey combined", err)
		unlock, err := broker.Listen.LockPublish("sess-1", key)
		testutil.FailErr(t, "LockPublish combined", err)

		done := make(chan tools.LocalNetworkResult, 1)
		go func() {
			res, askErr := broker.AwaitCombined(t.Context(), tools.LocalNetworkAsk{
				SecretPermission: perm,
				SessionID:        "sess-1", ProjectID: "proj-1", ToolCallID: "call-combined-sec",
				ProjectDir: t.TempDir(), ToolName: "command", Command: "serve-and-check",
				ListenPorts: []uint16{8082}, ConnectPorts: []uint16{8083},
			})
			if askErr != nil {
				t.Errorf("AwaitCombined error: %v", askErr)
			}
			done <- res
		}()
		testutil.WaitFor(t, "combined prepare completed", func() bool { return cp.suppressedCheckCount() >= 1 })
		addGrants(hitl.LocalPort{Port: 8082, Listen: true}, hitl.LocalPort{Port: 8083, Connect: true})
		unlock()

		res := <-done
		if !res.Authorized || res.SecretApproved || res.Raised || cp.count() != 0 {
			t.Fatalf("AwaitCombined = %+v (cards=%d), want Authorized=true SecretApproved=false Raised=false cards=0", res, cp.count())
		}
	})

	t.Run("joining_open_card_with_same_secret_approves_both", func(t *testing.T) {
		broker, cp, _ := newPortDecisionBroker(t)
		key, err := approvalstate.PortAskKey(perm.Key(listenAxisKey))
		testutil.FailErr(t, "PortAskKey shared", err)
		cp.mu.Lock()
		cp.states["cp-shared"] = &hitl.CheckpointResponse{CheckpointID: "cp-shared", Status: api.CheckpointStatusPending}
		cp.mu.Unlock()
		broker.Listen.RegisterPending("sess-1", key, "cp-shared")

		done := make(chan tools.LocalListenResult, 1)
		go func() {
			res, askErr := broker.AwaitListen(t.Context(), tools.LocalListenAsk{
				SecretPermission: perm,
				SessionID:        "sess-1", ProjectID: "proj-1", ToolCallID: "call-join-sec",
				ProjectDir: t.TempDir(), ToolName: "command", Command: "serve", Ports: []uint16{8080},
			})
			if askErr != nil {
				t.Errorf("AwaitListen join error: %v", askErr)
			}
			done <- res
		}()
		testutil.WaitFor(t, "joiner polls open shared card", func() bool { return cp.pollCount("cp-shared") >= 2 })
		cp.resolve("cp-shared", &hitl.CheckpointResponse{
			Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true},
		})
		res := <-done
		if !res.Authorized || !res.SecretApproved || cp.count() != 0 {
			t.Fatalf("joined card = %+v (new cards=%d), want Authorized=true SecretApproved=true new cards=0", res, cp.count())
		}
	})
}

type hookSuppressedCheckpoints struct {
	*controllablePendingCheckpoints
	once    sync.Once
	onCheck func()
}

func (h *hookSuppressedCheckpoints) ApprovalReviewSuppressed(ctx context.Context, sessionID, key string) (bool, error) {
	h.once.Do(h.onCheck)
	return h.controllablePendingCheckpoints.ApprovalReviewSuppressed(ctx, sessionID, key)
}

func TestRealCallWithPortGrantBetweenPrepareAndPublishStillAsksForSecret(t *testing.T) {
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	authority := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(authority.Close)

	listenRT := approvalstate.NewSandboxPortGrantRuntime()
	listenRT.SetPortGrantsSource(authority.PortGrants, approvalstate.PortDirectionListen)
	loopbackRT := approvalstate.NewSandboxPortGrantRuntime()
	loopbackRT.SetPortGrantsSource(authority.PortGrants, approvalstate.PortDirectionConnect)

	baseCP := newControllablePendingCheckpoints()
	rootDir := t.TempDir()
	const sessionID, projectID = "cap-session", "cap-project"
	var grantErr error
	hookedCP := &hookSuppressedCheckpoints{
		controllablePendingCheckpoints: baseCP,
		onCheck: func() {
			lp := hitl.LocalPort{Port: 5432, Connect: true}
			grant := hitl.ApprovalGrant{
				ID:                "grant-port-5432",
				Scope:             hitl.ApprovalGrantScopeChat,
				ChatSessionID:     sessionID,
				ProjectID:         projectID,
				ProjectDir:        rootDir,
				Predicate:         hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: lp.Pattern(), LocalPort: &lp},
				Title:             hitl.TitleAllowForThisChat,
				Coverage:          lp.Coverage(),
				GrantedByPersonID: testutil.HostOwner().ID,
			}
			_, grantErr = authority.ApplyGrant(grant)
		},
	}

	netBroker := &LocalNetworkCheckpointBroker{
		Store:       testutil.StandaloneChats{},
		Checkpoints: hookedCP, Listen: listenRT, Loopback: loopbackRT, Authority: authority,
		Posture: func(string) gate.Posture { return gate.PostureStrict },
	}
	var invocations atomic.Int32
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		invocations.Add(1)
		return "ok", nil
	}))
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	executor.Approvals.SetCheckpointManager(t.Context(), hookedCP, authority)
	executor.Network.SetEgressPostureSource(func(string) gate.Posture { return gate.PostureStrict })
	executor.Boundary.SetSessionListenGrant(func(_ context.Context, session, project string) (bool, []uint16) {
		return listenRT.SessionPortsForProject(session, project)
	})
	executor.Boundary.SetSessionLoopbackGrant(func(_ context.Context, session, project string) (bool, []uint16) {
		return loopbackRT.SessionPortsForProject(session, project)
	})
	executor.Capabilities.SetLocalListenGate(netBroker.ListenGate())
	executor.Capabilities.SetLoopbackConnectGate(netBroker.LoopbackGate())
	executor.Capabilities.SetLocalNetworkGate(netBroker)

	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProject(t, database, projectID)
	testdbseed.InsertSession(t, database, sessionID, projectID)
	values := credentialstoretest.Open(t, credentialstore.Slot{
		Path:      filepath.Join(t.TempDir(), credentialstore.VaultBasename),
		Namespace: credentialstore.NamespaceManagedSecrets, Context: "port grant secret test",
	}, func(string) bool { return true })
	service := secretcap.NewWithStore(database, values, nil)
	meta, err := service.CreateSettingsSecret(t.Context(), secretcap.CreateSettingsSecretRequest{
		ProjectID: projectID, PersonID: testdbseed.OwnerID(t, database), OperationID: "fixture-secret",
		Name: "Service password", Purpose: "local service", Value: "port-grant-secret-value",
	})
	testutil.FailErr(t, "create managed secret", err)
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build secret matcher", err)
	fingerprinter, err := secretmatch.NewFingerprinter([]byte(strings.Repeat("k", 32)))
	testutil.FailErr(t, "build fingerprinter", err)
	matcher.SetFingerprinter(fingerprinter)
	executor.Secrets.SetSecretResolver(service)
	executor.Secrets.SetSecretMatcher(matcher)

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID, ToolCallID: "call-real-secret", Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: rootDir, IsPrimary: true}}, ActiveRootID: "root"},
	}
	args := map[string]any{
		"command":            "setup --password " + meta.Reference,
		"capability_request": map[string]any{"loopback_connect": map[string]any{"ports": []any{5432}}},
	}

	done := make(chan error, 1)
	go func() {
		_, invokeErr := executor.Invoke(t.Context(), "command", args, tc)
		done <- invokeErr
	}()

	testutil.WaitFor(t, "secret approval card opens after port-only grant", func() bool {
		if baseCP.count() >= 1 {
			return true
		}
		select {
		case invokeErr := <-done:
			t.Fatalf("Invoke finished before secret card opened (err=%v, invocations=%d)", invokeErr, invocations.Load())
		default:
		}
		return false
	})
	testutil.FailErr(t, "apply port-only grant between prepare and publish", grantErr)
	if invocations.Load() != 0 {
		t.Fatalf("command executed %d times before secret card was answered", invocations.Load())
	}
	baseCP.mu.Lock()
	secretReq := baseCP.requests[0]
	baseCP.mu.Unlock()
	if _, isSecretScreen := secretReq.Payload.(*hitl.SecretScreen); !isSecretScreen && (secretReq.ApprovalPlan == nil || !slices.ContainsFunc(secretReq.ApprovalPlan.Subject.Targets, func(target hitl.ApprovalTarget) bool {
		return target.Kind == api.ApprovalTargetKindSecret
	})) {
		t.Fatalf("opened card is not a secret approval card: payload=%T plan=%+v", secretReq.Payload, secretReq.ApprovalPlan)
	}

	baseCP.resolve("cp-1", &hitl.CheckpointResponse{
		Status: api.CheckpointStatusApproved, Result: &hitl.DecisionResult{Approved: true},
	})
	if invokeErr := <-done; invokeErr != nil {
		t.Fatalf("Invoke after secret approval failed: %v", invokeErr)
	}
	if invocations.Load() != 1 {
		t.Fatalf("invocations after secret approval = %d, want 1", invocations.Load())
	}
}

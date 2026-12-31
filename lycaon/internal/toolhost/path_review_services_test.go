package toolhost

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type redirectGate struct {
	command.PathRefusalReviewer
	write command.SandboxWriteRootAsk
	read  command.SandboxReadPathAsk
}

func (g *redirectGate) Authorize(_ context.Context, in command.SandboxWriteRootAsk) (command.SandboxWriteRootResult, error) {
	g.write = in
	return command.SandboxWriteRootResult{Authorized: true, Access: &pathgrant.Path{Path: in.ProposedWriteRoot, Access: pathgrant.AccessWrite}}, nil
}

func (g *redirectGate) AuthorizeRead(_ context.Context, in command.SandboxReadPathAsk) (command.SandboxReadPathResult, error) {
	g.read = in
	return command.SandboxReadPathResult{Authorized: true}, nil
}

func (*redirectGate) SessionReadPaths(context.Context, string, string) []string  { return nil }
func (*redirectGate) SessionWriteRoots(context.Context, string, string) []string { return nil }

func TestRedirectReviewsCarrySubjectScopeAndSingleUseAccess(t *testing.T) {
	executor := toolexecution.NewExecutor(nil, nil, "")
	executor.Approvals.SetCheckpointManager(t.Context(), nil, settings.NewBypassApprovalGate())
	defer func() {
		testutil.FailErr(t, "release approval resolver", executor.Approvals.ReleaseEgressResolver(t.Context()))
	}()
	services := CommandServices{paths: executor.Boundary}
	gate := &redirectGate{}
	services.SetSandboxWriteRootGate(gate)

	root := pathgrant.Canonical(t.TempDir())
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session", ParentSessionID: "parent", ProjectID: "project", ToolCallID: "call"},
		Source:   tools.InvocationSource{ActiveRootID: "root", Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}},
		Host:     tools.InvocationHost{SessionScratchDir: t.TempDir(), SessionOutputDir: t.TempDir()},
	}
	target := filepath.Join(pathgrant.Canonical(t.TempDir()), "result")
	subject, err := pathgrant.OutputRedirectSubject(target)
	testutil.FailErr(t, "make redirect subject", err)
	written, err := executor.Boundary.ReviewRedirectRoot(t.Context(), tc, "redirect", ">", subject)
	testutil.FailErr(t, "review write", err)
	scope := confine.ControlPlaneAccessScope{Roots: tools.ConfineRootsForAction(tc), SessionScratch: tc.Host.SessionScratchDir, SessionOutput: tc.Host.SessionOutputDir}
	wantWrite := command.SandboxWriteRootAsk{
		SessionID: "session", ParentSessionID: "parent", ProjectID: "project", ToolCallID: "call", ProjectDir: root,
		ToolName: "command", Command: "> " + target, ProposedWriteRoot: target, Files: tools.NewFilePlacer(tc), ReviewExecutionID: "redirect", Subject: &subject,
		SessionScratchRoot: tc.Host.SessionScratchDir, SessionOutputRoot: tc.Host.SessionOutputDir, ControlPlaneScope: scope,
	}
	if !reflect.DeepEqual(gate.write, wantWrite) || !slices.Equal(written.Files.ApprovedFileAccess, []pathgrant.Path{{Path: target, Access: pathgrant.AccessWrite}}) {
		t.Fatalf("write review = %+v, installed access = %+v", gate.write, written.Files.ApprovedFileAccess)
	}

	read, err := executor.Boundary.ReviewRedirectRead(t.Context(), tc, tools.RedirectRead{Operator: "<", Path: target, Closed: true})
	testutil.FailErr(t, "review read", err)
	wantRead := command.SandboxReadPathAsk{
		SessionID: "session", ParentSessionID: "parent", ProjectID: "project", ToolCallID: "call", ProjectDir: root,
		ToolName: "command", Command: "< " + target, ProposedReadPath: target, Files: tools.NewFilePlacer(tc),
		SessionScratchRoot: tc.Host.SessionScratchDir, SessionOutputRoot: tc.Host.SessionOutputDir, ControlPlaneScope: scope,
	}
	if !reflect.DeepEqual(gate.read, wantRead) || !slices.Equal(read.Files.SessionReadPaths, []string{target}) {
		t.Fatalf("read review = %+v, installed paths = %+v", gate.read, read.Files.SessionReadPaths)
	}
}

func TestReleaseSessionRunExpiresOnlyItsSingleUsePermit(t *testing.T) {
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources())
	store := gate.(hitl.CapabilityGrantStore)
	defer store.Close()
	services := AuthorityServices{approvalGate: gate}
	path := filepath.Join(t.TempDir(), "state")
	binding := confine.ControlPlaneAccessBinding{Path: path, ResolvedPath: path, Subject: confine.ControlPlaneStateTree, Access: confine.AccessRead, ParentIdentity: "parent", EntryIdentity: "entry"}
	for _, session := range []string{"finished", "active"} {
		created, err := gate.ApplyGrant(hitl.ApprovalGrant{
			ID: "permit-" + session, Scope: hitl.ApprovalGrantScopeOnce, ChatSessionID: session,
			Permit:    &hitl.PermitBinding{Identity: hitl.EffectPermitIdentity{SessionID: session, ToolCallID: "call"}, ActionDigest: "action"},
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryControlPlane, Pattern: path, ControlPlane: &hitl.ApprovalControlPlaneAccess{ProjectID: "project", Binding: binding}},
		})
		testutil.FailErr(t, "install single-use permit", err)
		if !created {
			t.Fatalf("missing grant for %s", session)
		}
	}
	permit := func(session string) *confine.ControlPlanePermit {
		return store.ControlPlanePermit(confine.ControlPlaneInvocation{SessionID: session, ToolCallID: "call", ProjectID: "project"}, binding, "action")
	}
	if permit("finished") == nil || permit("active") == nil {
		t.Fatal("expected both sessions to start with a permit")
	}
	services.ReleaseSessionRun("finished")
	if permit("finished") != nil || permit("active") == nil {
		t.Fatal("run release did not isolate the finished session's permit")
	}
}

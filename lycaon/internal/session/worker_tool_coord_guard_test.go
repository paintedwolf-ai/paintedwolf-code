package session_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"

	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBeforeWorkerWriteRejectsReadScopedMutation(t *testing.T) {
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, t.TempDir())
	mgr := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	q, qReads := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	dir := t.TempDir()
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"internal/**"}}
	_, err := q.Enqueue(context.Background(), api.WorkerTask{
		ID:              "job-read",
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "read scout mis-dispatch",
		Brief:     "fixture",
		Scope:     &readScope,
		Status:    api.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue read worker", err)
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job-read"}, Turn: tools.InvocationTurn{TurnSurfaceID: "implement_dispatch"}}
	err = mgr.Workers.Workspaces.BeforeWorkerWrite(context.Background(), tctx, tools.WorkerWriteTarget{RootID: "root", Path: "src/foo.go"})
	if err == nil {
		t.Fatal("expected read-scoped mutation reject")
	}
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) {
		t.Fatalf("expected ToolReject: %T %v", err, err)
	}
	if reject.Code != policycode.TaskScopeReadMutationDenied {
		t.Fatalf("code = %q want %q", reject.Code, policycode.TaskScopeReadMutationDenied)
	}
}

func TestBeforeWorkerWriteAllowsPathOutsideSuggestion(t *testing.T) {
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, t.TempDir())
	mgr := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	q, qReads := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/allowed/**"}}
	_, err := q.Enqueue(context.Background(), api.WorkerTask{
		ID: "job-write", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(), AgentType: "implementer", Prompt: "scoped write", Brief: "fixture",
		Scope: &writeScope, Status: api.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue write worker", err)
	err = mgr.Workers.Workspaces.BeforeWorkerWrite(context.Background(), tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job-write"}}, tools.WorkerWriteTarget{RootID: "root", Path: "src/outside.go"})
	testutil.FailErr(t, "write outside suggested path", err)
}

func TestEnsureWorkerBranchLeavesReadScopedWorkerAttached(t *testing.T) {
	mgr, ctx := readScopedWorkerManager(t, "job-read-branch", api.TaskScopeModeRead)
	tctx, err := mgr.Workers.Workspaces.EnsureBranch(ctx, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job-read-branch"}})
	testutil.FailErr(t, "ensure read worker branch", err)
	if tctx.Source.WorkerBranchRoot != "" {
		t.Fatalf("WorkerBranchRoot = %q, want source-attached", tctx.Source.WorkerBranchRoot)
	}
	if tctx.Source.BranchWorkspace != nil {
		t.Fatal("read worker must not carry a branch workspace")
	}
	if tctx.Source.SourceWorkspaceKind != api.SourceWorkspaceKindProject {
		t.Fatalf("workspace kind = %q, want project: a read worker reads the project tree and its open documents", tctx.Source.SourceWorkspaceKind)
	}
}

func TestEnsureWorkerBranchFailsWriteScopeWithoutWorkspace(t *testing.T) {
	mgr, ctx := readScopedWorkerManager(t, "job-write-branch", api.TaskScopeModeWrite)
	if _, err := mgr.Workers.Workspaces.EnsureBranch(ctx, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job-write-branch"}}); err == nil {
		t.Fatal("expected claim failure for a write worker with no workspace manager")
	}
}

func TestWorkerReadToolsIgnoreSuggestedPaths(t *testing.T) {
	ctx := context.Background()
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, t.TempDir())
	mgr := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	queue, queueReads := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(queueReads, queue, queue.Branches)
	scope := api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"docs/README.md"}}
	parent, err := sessions.Sessions.Get(ctx, "parent")
	testutil.FailErr(t, "read parent", err)
	child, err := sessions.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create child", err)
	_, err = queue.Enqueue(ctx, api.WorkerTask{
		ID: "job-read-discovery", ParentSessionID: child.ParentSessionID,
		ChildSessionID: child.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(), AgentType: "repo-researcher",
		Prompt: "inspect documentation", Brief: "fixture", Scope: &scope,
		Status: api.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue discovery worker", err)

	tctx, err := mgr.Workers.Workspaces.Enrich(ctx, child, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job-read-discovery"}})
	testutil.FailErr(t, "enrich worker context", err)
	registry := tools.NewDefaultRegistry()
	for _, name := range []string{"list_dir", "read"} {
		err := registry.Register(name, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			return "ok", nil
		})
		testutil.FailErr(t, "register "+name, err)
	}
	executor := toolexecution.NewExecutor(nil, registry, "implement")
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{name: "list_dir", args: map[string]any{"path": "."}},
		{name: "read", args: map[string]any{"path": "lycaon/internal/tools/executor_impl.go"}},
	} {
		out, invokeErr := executor.Invoke(ctx, call.name, call.args, tctx)
		testutil.FailErr(t, "invoke "+call.name, invokeErr)
		if out != "ok" {
			t.Fatalf("%s output = %q, want ok", call.name, out)
		}
	}
}

func readScopedWorkerManager(t *testing.T, jobID string, mode api.TaskScopeMode) (*session.Host, context.Context) {
	t.Helper()
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, t.TempDir())
	mgr := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	q, qReads := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	scope := api.TaskScope{Mode: mode, Paths: []string{"."}}
	ctx := context.Background()
	_, err := q.Enqueue(ctx, api.WorkerTask{
		ID:              jobID,
		ParentSessionID: "parent",
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   t.TempDir(),
		AgentType:       "web-researcher",
		Prompt:          "fetch release notes",
		Brief:           "fixture",
		Scope:           &scope,
		Status:          api.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue branch worker", err)
	return mgr, ctx
}

func TestEmptyWorkspaceBaselineIsValidAndDetectsLaterCreation(t *testing.T) {
	dir := t.TempDir()
	ref := testbaseline.Capture(t, "root", dir)
	baseline, err := workspacebaseline.Open(t.Context(), ref, workspacebaseline.ContentStore(ref))
	testutil.FailErr(t, "open empty baseline", err)
	defer func() { _ = baseline.Close() }()
	testutil.FailErr(t, "write greenfield file", os.WriteFile(filepath.Join(dir, "new.go"), []byte("package new\n"), 0o644))
	changed, err := baseline.ChangeSet(t.Context(), []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, dir)
	testutil.FailErr(t, "compare empty baseline", err)
	if len(changed) != 1 || changed[0].Path != "new.go" || changed[0].Kind != workspacebaseline.ChangeCreated {
		t.Fatalf("changed = %v", changed)
	}
}

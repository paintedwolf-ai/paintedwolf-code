package session_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBeforeWorkerWriteRejectsReadScopedMutation(t *testing.T) {
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, t.TempDir())
	mgr := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	q := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(q, q.Branches)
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
	err = mgr.Workers.Workspaces.BeforeWorkerWrite(context.Background(), tctx, projectpaths.WorkerWrite(context.Background(), tctx, "src/foo.go"))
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

func TestReadWorkerNativeWriteRefusedBeforeTouch(t *testing.T) {
	mgr, ctx := readScopedWorkerManager(t, "job-read", api.TaskScopeModeRead)
	dir := t.TempDir()
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	tctx, err := mgr.Workers.Workspaces.Enrich(ctx, child, tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "job-read", Agent: "implementer"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: dir, IsPrimary: true}}, ActiveRootID: "p"},
	})
	testutil.FailErr(t, "enrich read worker", err)
	write := native.WriteTool{Boundary: sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID:    "implementer",
		Tools: map[string]bool{"write": true},
	}})}
	for _, path := range []string{"item.txt", " "} {
		_, err := write.Run(ctx, map[string]any{"path": path, "content": "new"}, tctx)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.ReadOnlyWriteDenied {
			t.Errorf("native write %q returned %v", path, err)
		}
	}
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect project", err)
	if touches := mgr.Workers.Workspaces.Touches.Paths("job-read"); len(entries) != 0 || len(touches) != 0 {
		t.Fatalf("read worker left files %v or touches %q", entries, touches)
	}
}

func TestBeforeWorkerWriteAllowsPathOutsideSuggestion(t *testing.T) {
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "parent", testdbseed.DefaultProjectID, t.TempDir())
	mgr := session.NewHost(sessions, session.Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	q := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(q, q.Branches)
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/allowed/**"}}
	_, err := q.Enqueue(context.Background(), api.WorkerTask{
		ID: "job-write", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(), AgentType: "implementer", Prompt: "scoped write", Brief: "fixture",
		Scope: &writeScope, Status: api.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue write worker", err)
	service := mgr.Workers.Workspaces
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job-write", HandoffSessionID: "parent", HandoffAgentID: "job-write"}}
	tctx.Source.Roots = []projectroot.RootRef{{ID: "p", Path: t.TempDir(), IsPrimary: true}}
	tctx.Source.WorkerBranchRoot = t.TempDir()
	tctx.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = service.BeforeWorkerWrite(ctx, tctx, projectpaths.WorkerWrite(ctx, tctx, "src/canceled.go"))
	if !errors.Is(err, workerworkspace.ErrTaskUnavailable) || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled job read returned %v", err)
	}
	service.SetCalls(call.NewSQLManager(sessions.DB(), nil))
	err = service.BeforeWorkerWrite(t.Context(), tctx, projectpaths.WorkerWrite(t.Context(), tctx, "src/unreserved.go"))
	if !errors.Is(err, call.ErrSessionNotFound) {
		t.Errorf("missing reservation binding returned %v", err)
	}
	if touches := service.Touches.Paths("job-write"); len(touches) != 0 || service.TrackerFor("job-write") != nil {
		t.Fatalf("failed writes left touches %q or a tracker", touches)
	}
	calls := call.NewSQLManager(sessions.DB(), call.StoreSessionLookup{Get: func(ctx context.Context, id string) (string, error) {
		sess, err := sessions.Sessions.Get(ctx, id)
		if err != nil {
			return "", err
		}
		return sess.WorkspacePath, nil
	}})
	service.SetCalls(calls)
	testutil.FailErr(t, "write outside suggested path", service.BeforeWorkerWrite(t.Context(), tctx, projectpaths.WorkerWrite(t.Context(), tctx, "src/outside.go")))
	held, err := calls.ListActiveReservations(t.Context(), "parent")
	testutil.FailErr(t, "read reservations", err)
	if len(held) != 1 || held[0].Agent != "job-write" || held[0].Path != "src/outside.go" {
		t.Fatalf("reservations = %+v", held)
	}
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
	queue := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(queue, queue.Branches)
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
	q := workertest.OnDatabase(t, sessions.DB(), 8)
	mgr.SetWorkerQueue(q, q.Branches)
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

func TestWorkspaceSnapshotDetectsFileChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "src", "a.go")
	testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("v1"), 0o644))
	baseline, err := session.SnapshotWorkspace(dir)
	testutil.FailErr(t, "snapshot workspace", err)
	if len(baseline) != 1 {
		t.Fatalf("baseline = %+v", baseline)
	}
	testutil.FailErr(t, "change file", os.WriteFile(path, []byte("v2-longer"), 0o644))
	changed := session.DiffWorkspaceSnapshot(dir, baseline)
	if len(changed) != 1 || changed[0] != "src/a.go" {
		t.Fatalf("changed = %v", changed)
	}
}

func TestWorkspaceSnapshotWalksTree(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	testutil.FailErr(t, "write root file", os.WriteFile(filepath.Join(dir, "index.html"), []byte("root"), 0o644))
	testutil.FailErr(t, "write nested file", os.WriteFile(filepath.Join(dir, "src", "game.js"), []byte("game"), 0o644))
	baseline, err := session.SnapshotWorkspace(dir)
	testutil.FailErr(t, "snapshot workspace", err)
	for _, rel := range []string{"index.html", "src/game.js"} {
		if _, ok := baseline[rel]; !ok {
			t.Fatalf("baseline missing %s: %+v", rel, baseline)
		}
	}
}

func TestEmptyWorkspaceBaselineIsValidAndDetectsLaterCreation(t *testing.T) {
	dir := t.TempDir()
	ref := testbaseline.Capture(t, "root", dir)
	baseline, err := workspacebaseline.Open(t.Context(), ref, workspacebaseline.ContentStore(ref))
	testutil.FailErr(t, "open empty baseline", err)
	defer func() { _ = baseline.Close() }()
	testutil.FailErr(t, "write greenfield file", os.WriteFile(filepath.Join(dir, "new.go"), []byte("package new\n"), 0o644))
	changed, err := baseline.Changes(t.Context(), []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, dir)
	testutil.FailErr(t, "compare empty baseline", err)
	if len(changed) != 1 || changed[0] != "new.go" {
		t.Fatalf("changed = %v", changed)
	}
}

func TestWorkspaceSnapshotDetectsDeletion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gone.go")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("package gone\n"), 0o644))
	baseline, err := session.SnapshotWorkspace(dir)
	testutil.FailErr(t, "snapshot workspace", err)
	testutil.FailErr(t, "remove file", os.Remove(path))
	changed := session.DiffWorkspaceSnapshot(dir, baseline)
	if len(changed) != 1 || changed[0] != "gone.go" {
		t.Fatalf("changed = %v", changed)
	}
}

func TestWorkspaceSnapshotSkipsGitlinkFiles(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir worktree", os.MkdirAll(filepath.Join(dir, "worktree"), 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "worktree", "main.go"), []byte("package main\n"), 0o644))
	testutil.FailErr(t, "write gitlink", os.WriteFile(filepath.Join(dir, "worktree", ".git"), []byte("gitdir: /real/repo/.git/worktrees/wt\n"), 0o644))

	baseline, err := session.SnapshotWorkspace(dir)
	testutil.FailErr(t, "snapshot workspace", err)
	if _, ok := baseline["worktree/main.go"]; !ok {
		t.Fatalf("missing worktree/main.go in %+v", baseline)
	}
	if _, ok := baseline["worktree/.git"]; ok {
		t.Fatalf("snapshot must omit gitlink file: %+v", baseline)
	}
}

func TestWorkerNativeWriteUsesBranchAddress(t *testing.T) {
	for _, layout := range []string{"single", "multiple"} {
		t.Run(layout, func(t *testing.T) {
			mgr, ctx := readScopedWorkerManager(t, "job-write", api.TaskScopeModeWrite)
			branch := t.TempDir()
			active := branch
			roots := []projectroot.RootRef{{ID: "p", Label: "primary", Path: t.TempDir(), IsPrimary: true}}
			if layout == "multiple" {
				roots = append(roots, projectroot.RootRef{ID: "s", Label: "secondary", Path: t.TempDir()})
				dir, err := projectroot.BranchDirForID("p")
				testutil.FailErr(t, "branch directory", err)
				active = filepath.Join(branch, dir)
			}
			testutil.FailErr(t, "create literal directory", os.MkdirAll(filepath.Join(active, "@types"), 0o755))
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{WorkerJobID: "job-write", Agent: "implementer"},
				Source: tools.InvocationSource{
					Roots: roots, ActiveRootID: "p", WorkerBranchRoot: branch,
					BranchWorkspace: testutil.CompleteBranchWorkspace{}, WorkerCoord: mgr.Workers.Workspaces,
				},
			}
			write := native.WriteTool{Boundary: sandbox.NewBoundary(sandbox.Config{RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
				ID:    "implementer",
				Tools: map[string]bool{"write": true},
			}})}
			types := filepath.Join(active, "@types", "a.d.ts")
			for _, pair := range []struct{ operand, want string }{
				{types, types},
				{"folder/../item.txt", filepath.Join(active, "item.txt")},
				{active, ""},
				{"../x", ""},
			} {
				_, err := write.Run(ctx, map[string]any{"path": pair.operand, "content": "new"}, tc)
				if pair.want == "" {
					if err == nil {
						t.Errorf("accepted invalid target %q", pair.operand)
					}
					continue
				}
				if err != nil {
					t.Errorf("write %q: %v", pair.operand, err)
					continue
				}
				got, err := os.ReadFile(pair.want)
				if err != nil || string(got) != "new" {
					t.Errorf("read %q: %q, %v", pair.want, got, err)
				}
			}
		})
	}
}

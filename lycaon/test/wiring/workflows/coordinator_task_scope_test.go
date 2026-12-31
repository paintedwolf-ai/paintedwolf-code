package workflows

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestCoordinatorTaskScopeDispatchReadFanOutParallelWriteAllowed(t *testing.T) {
	h := wiring.BuildForTest(t)
	ctx := context.Background()
	dir := t.TempDir()

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, dir)
	testutil.FailErr(t, "create session", err)

	q := h.Workers.Queue
	capDeps := workeradmission.WorkerCycleGuardDeps{
		Workers: h.Workers.Tasks,
		Limits: func(context.Context, string) (workflowfacts.ParallelTaskLimits, error) {
			return workflowfacts.ParallelTaskLimits{Total: 3, Read: 3, Write: 1}, nil
		},
	}
	readScopes := []api.TaskScope{
		{Mode: api.TaskScopeModeRead, Paths: []string{"internal/scout-a/**"}},
		{Mode: api.TaskScopeModeRead, Paths: []string{"internal/scout-b/**"}},
		{Mode: api.TaskScopeModeRead, Paths: []string{"internal/scout-c/**"}},
	}
	for i, scope := range readScopes {
		gc := observeReadScoutSpawn(t, ctx, capDeps, sess, []any{scope.Paths[0]})
		if _, rejected := gc.RejectData[policycode.CoordinatorWorkerInFlight.String()]; rejected || gc.Workers.WorkerSpawnBlocked {
			t.Fatalf("expected read scout %d allowed", i+1)
		}
		s := scope
		_, err = q.Enqueue(ctx, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
			AgentType: "path-explorer",
			Prompt:    "scout",
			Brief:     "fixture",
			Scope:     &s,
			Status:    api.WorkerStatusPending,
		})
		testutil.FailErr(t, "enqueue read scout", err)
	}
	gc := observeReadScoutSpawn(t, ctx, capDeps, sess, []any{readScopes[0].Paths[0]})
	if !gc.Workers.WorkerSpawnBlocked || gc.Workers.MaxWorkers != 3 || gc.Workers.ActiveWorkerCount != 3 {
		t.Fatalf("expected reject at total cap after three read scouts; blocked=%v active=%d max=%d", gc.Workers.WorkerSpawnBlocked, gc.Workers.ActiveWorkerCount, gc.Workers.MaxWorkers)
	}
	if _, observed := gc.RejectData[policycode.CoordinatorWorkerInFlight.String()]; !observed {
		t.Fatalf("guard did not stamp reject data at total cap; reject data = %v", gc.RejectData)
	}

	_, err = guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfig", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	q2, q2Reads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, sess.ID)
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers:         q2Reads,
		Limits: func(context.Context, string) (workflowfacts.ParallelTaskLimits, error) {
			return workflowfacts.ParallelTaskLimits{Total: 2, Write: 2}, nil
		},
	}
	writeScope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"internal/auth/**"}}
	_, err = q2.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "write auth",
		Brief:     "fixture",
		Scope:     &writeScope,
		Status:    api.WorkerStatusPending,
	})
	testutil.FailErr(t, "enqueue write worker", err)

	overlapArgs := map[string]any{
		"agent_type": "implementer",
		"brief":      map[string]any{"goal": "parallel write same area", "done_when": []any{"Return grounded results."}},
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"internal/auth/x.go"},
		},
	}
	gc = oartest.ToolCallContext("task", nil)
	testutil.FailErr(t, "Observe overlapping write", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, overlapArgs), gc))
	if len(gc.Invocation.ArgValidationErrors) > 0 || gc.Workers.WorkerSpawnBlocked || len(gc.RejectData) > 0 {
		t.Fatalf("expected overlapping write scope allowed: argErrors=%v blocked=%v rejectData=%v",
			gc.Invocation.ArgValidationErrors, gc.Workers.WorkerSpawnBlocked, gc.RejectData)
	}

	overlapScope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"internal/auth/x.go"}}
	_, err = q2.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "parallel write auth",
		Brief:     "fixture",
		Scope:     &overlapScope,
		Status:    api.WorkerStatusPending,
	})
	testutil.FailErr(t, "enqueue second overlapping write worker", err)

	// Control: once active write workers reach the cap, a third overlapping dispatch is blocked.
	gc = oartest.ToolCallContext("task", nil)
	testutil.FailErr(t, "Observe third write at cap", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, overlapArgs), gc))
	if !gc.Workers.WorkerSpawnBlocked || gc.Workers.ActiveWorkerCount != 2 || gc.Workers.MaxWorkers != 2 {
		t.Fatalf("expected block at worker cap; blocked=%v active=%d max=%d",
			gc.Workers.WorkerSpawnBlocked, gc.Workers.ActiveWorkerCount, gc.Workers.MaxWorkers)
	}
	if _, observed := gc.RejectData[policycode.CoordinatorWorkerInFlight.String()]; !observed {
		t.Fatalf("guard did not stamp reject data at worker cap; reject data = %v", gc.RejectData)
	}
}

func TestWorkerScopeFactsAcrossAssignmentAndPreamble(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"src", "linked"} {
		testutil.FailErr(t, "create project directory", os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	testutil.FailErr(t, "seed linked checkout", os.WriteFile(filepath.Join(root, "linked", ".git"), []byte("gitdir: /repo/.git/worktrees/example\n"), 0o644))

	for _, tc := range []struct {
		name           string
		mode           api.TaskScopeMode
		paths          []string
		absent, linked bool
	}{
		{"read missing", api.TaskScopeModeRead, []string{"new/**"}, false, false},
		{"write missing", api.TaskScopeModeWrite, []string{"new/**", "other/file.go"}, true, false},
		{"write existing", api.TaskScopeModeWrite, []string{"src/**"}, false, false},
		{"write mixed", api.TaskScopeModeWrite, []string{"new/**", "src/**"}, false, false},
		{"read linked", api.TaskScopeModeRead, []string{"linked/main.go"}, false, false},
		{"write linked missing", api.TaskScopeModeWrite, []string{"linked/main.go"}, true, true},
		{"write linked existing", api.TaskScopeModeWrite, []string{"src/**", "linked/**"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := api.TaskScope{Mode: tc.mode, Paths: tc.paths}
			preamble := taskbrief.BuildPreambleData(root, []string{"src/**", "new/**"}, &scope)
			assignment := inject.BuildWorkerTaskAssignmentData(t.Context(), inject.WorkerTaskAssignmentInput{ProjectDir: root, Scope: scope, HasGit: true})
			if !slices.Equal(preamble.TouchPaths, []string{"src/**"}) || preamble.ScopeAbsent != tc.absent {
				t.Fatalf("touch paths=%v absent=%v, want only existing touch paths and absent=%v", preamble.TouchPaths, preamble.ScopeAbsent, tc.absent)
			}
			if preamble.ScopeMode != string(tc.mode) || assignment.ScopeMode != string(tc.mode) || !slices.Equal(preamble.ScopePaths, tc.paths) || !slices.Equal(assignment.ScopePaths, tc.paths) {
				t.Fatalf("scope %v became preamble %s %v and assignment %s %v", scope, preamble.ScopeMode, preamble.ScopePaths, assignment.ScopeMode, assignment.ScopePaths)
			}
			if preamble.LinkedCheckout != tc.linked || assignment.LinkedCheckout != tc.linked || assignment.HasGit != (tc.mode == api.TaskScopeModeRead) {
				t.Fatalf("linked checkout: preamble=%v assignment=%v, want %v; git access=%v", preamble.LinkedCheckout, assignment.LinkedCheckout, tc.linked, assignment.HasGit)
			}
		})
	}
}

func resolveObservedTask(t *testing.T, args map[string]any) workeradmission.TaskIdentity {
	t.Helper()
	identity, err := (workeradmission.TaskIdentityResolver{}).Resolve(t.Context(), "parent-1", args)
	testutil.FailErr(t, "resolve observed task", err)
	return identity
}

func TestTaskAdmissionUsesTheExecutedIdentity(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop())
	for _, tc := range []struct{ name, agent, mode string }{
		{"explicit read", "repo-researcher", "read"},
		{"explicit write", "implementer", "write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := h.ProjectDir(t, tc.name)
			testutil.FailErr(t, "seed project dir", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
			testutil.FailErr(t, "seed project source", os.WriteFile(filepath.Join(dir, "src", "main.go"), []byte("package main\n"), 0o644))
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
			testutil.FailErr(t, "create coordinator", err)
			call := wiring.WiringToolContext(sess.ID, dir)
			call.Identity.Agent, call.Identity.ProjectID, call.Identity.ToolCallID = "coordinator", sess.ProjectID, uuid.NewString()
			testutil.FailErr(t, "resolve project root", h.DB.QueryRowContext(ctx, "SELECT id FROM project_roots WHERE project_id = ? AND path = ?", sess.ProjectID, dir).Scan(&call.Source.ActiveRootID))
			call.Source.Roots[0].ID = call.Source.ActiveRootID
			sess.WorkspaceRootID = call.Source.ActiveRootID
			wiring.AttachDefaultAmbient(t, h, ctx, sess.ID)
			_, err = h.ToolRegistry.Run(ctx, "update_progress", map[string]any{
				"replace": []any{map[string]any{"label": "Complete assigned work", "state": "pending"}},
			}, call)
			testutil.FailErr(t, "record progress", err)
			scope := api.TaskScope{Mode: api.TaskScopeMode(tc.mode), Paths: []string{"src/**"}}
			args := map[string]any{"agent_type": tc.agent, "scope": map[string]any{"mode": tc.mode, "paths": []any{"src/**"}}, "brief": map[string]any{"goal": "Continue assigned work", "done_when": []any{"Return grounded results"}}}
			before, err := json.Marshal(args)
			testutil.FailErr(t, "capture original arguments", err)
			_, blocked, err := h.Sessions.Manager.Coordinator.Guards.BeforeTool(ctx, sess, nil, "task", args)
			testutil.FailErr(t, "admit effective identity", err)
			if blocked {
				t.Fatal("task admission blocked")
			}
			call.Identity.ToolCallID = uuid.NewString()
			_, err = h.ToolRegistry.Run(ctx, "task", args, call)
			testutil.FailErr(t, "execute admitted task", err)
			task, err := h.Workers.Tasks.TaskReceipt(ctx, sess.ID, call.Identity.ToolCallID)
			testutil.FailErr(t, "read task receipt", err)
			if task == nil || task.AgentType != tc.agent || !reflect.DeepEqual(task.EffectiveScope(), scope) {
				t.Fatalf("executed identity = %+v, want %s %+v", task, tc.agent, scope)
			}
			after, err := json.Marshal(args)
			testutil.FailErr(t, "capture retained arguments", err)
			if string(before) != string(after) {
				t.Fatal("admission changed original tool arguments")
			}
		})
	}
}

func TestTaskAdmissionPreservesTypedResolutionFailure(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, h.ProjectDir(t, "invalid-identity"))
	testutil.FailErr(t, "create coordinator", err)
	for _, tc := range []struct {
		name string
		args map[string]any
		code string
	}{
		{"unknown profile", map[string]any{"agent_type": "missing-worker", "scope": map[string]any{"mode": "write"}}, "WORKER_TYPE_UNAVAILABLE"},
		{"missing identity", map[string]any{}, "TOOL_ARGS_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := h.Sessions.Manager.Coordinator.Guards.BeforeTool(t.Context(), sess, nil, "task", tc.args)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code.String() != tc.code {
				t.Fatalf("rejection = %v, want typed %s", err, tc.code)
			}
		})
	}
}

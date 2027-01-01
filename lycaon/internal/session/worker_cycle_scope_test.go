package session_test

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func observeTaskInFlight(t *testing.T, ctx context.Context, deps workeradmission.WorkerCycleGuardDeps, sess *api.Session, args map[string]any) *oar.GuardContext {
	t.Helper()
	gc := oartest.ToolCallContext("workers.insert", nil)
	testutil.FailErr(t, "workeradmission.ObserveTaskDispatch", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, args), gc))
	return gc
}

func formatObserved(t *testing.T, fmttr *guidance.StaticRejectFormatter, gc *oar.GuardContext, code string) string {
	t.Helper()
	if fmttr == nil {
		return code
	}
	formatted, err := fmttr.Format(t.Context(), code, gc.RejectData[code])
	testutil.FailErr(t, "Format", err)
	return formatted
}

func TestObserveCoordinatorTaskReadRepoWideAllowed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "path-explorer",
		"brief":      testTaskBrief("repo-wide read scout"),
		"scope": map[string]any{
			"mode":  "read",
			"paths": []any{"**"},
		},
	})
	if evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) {
		t.Fatal("expected read ** allowed")
	}
}

func TestObserveCoordinatorTaskMutationAgentRequiresWriteScope(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfig", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
	}
	for _, agentType := range []string{"implementer", "plan-writer"} {
		capable, known := prompts.AgentMutationCapable(agentType)
		if !known || !capable {
			t.Fatalf("%s mutation capability = %v, known = %v", agentType, capable, known)
		}
		gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
			"agent_type": agentType,
			"brief":      testTaskBrief("fix without write scope"),
		})
		if !evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) {
			t.Fatalf("%s: expected TASK_SCOPE_WRITE_REQUIRED", agentType)
		}
		if !strings.Contains(formatObserved(t, guidance.NewStaticRejectFormatter(cfg), gc, policycode.TaskScopeWriteRequired.String()), policycode.TaskScopeWriteRequired.String()) {
			t.Fatalf("%s: format missing code", agentType)
		}
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("explicit read scope"),
		"scope": map[string]any{
			"mode":  "read",
			"paths": []any{"internal/auth/**"},
		},
	})
	if !evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) {
		t.Fatal("implementer read scope: expected TASK_SCOPE_WRITE_REQUIRED")
	}
}

func TestObserveCoordinatorTaskReadOnlyProfileRejectsWriteScope(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfig", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "repo-researcher",
		"brief":      testTaskBrief("write report on readonly profile"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"docs/report.md"},
		},
	})
	if !evaluateHasCode(t, gc, policycode.TaskScopeProfileReadOnly.String()) {
		t.Fatal("expected TASK_SCOPE_PROFILE_READ_ONLY")
	}
	if !strings.Contains(formatObserved(t, guidance.NewStaticRejectFormatter(cfg), gc, policycode.TaskScopeProfileReadOnly.String()), policycode.TaskScopeProfileReadOnly.String()) {
		t.Fatal("format missing TASK_SCOPE_PROFILE_READ_ONLY")
	}
}

func TestObserveCoordinatorTaskImplementerWriteScopeAllowed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("update request handlers"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"internal/http/**"},
		},
	})
	if evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) || evaluateHasCode(t, gc, policycode.TaskScopeProfileReadOnly.String()) {
		t.Fatal("implementer write scope must be allowed")
	}
}

func TestObserveCoordinatorTaskWritePathsOptional(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("write without paths"),
		"scope": map[string]any{
			"mode": "write",
		},
	})
	if evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) || evaluateHasCode(t, gc, policycode.TaskScopeProfileReadOnly.String()) {
		t.Fatal("write mode without suggested paths must be allowed")
	}
}

func TestObserveCoordinatorTaskRepoWideSuggestionAllowed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("too broad"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"**/*"},
		},
	})
	if evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) || evaluateHasCode(t, gc, policycode.TaskScopeProfileReadOnly.String()) {
		t.Fatal("repo-wide suggested paths must be allowed")
	}
}

func TestParallelWriteWorkersNonOverlappingAllowed(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: qReads,
	}
	_, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "write auth",
		Brief:     "fixture",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"internal/auth/login.go"}},
	})
	testutil.FailErr(t, "Enqueue", err)

	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("parallel write other area"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"internal/billing/invoice.go"},
		},
	})
	if evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) {
		t.Fatal("expected parallel non-overlapping write allowed")
	}
}

func TestParallelWriteWorkersOverlappingAllowed(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: qReads,
	}
	_, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "write parser",
		Brief:     "fixture",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"shellsim/parser.py"}},
	})
	testutil.FailErr(t, "Enqueue", err)

	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("parallel write overlapping scope"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"shellsim/parser.py"},
		},
	})
	if evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) {
		t.Fatal("expected overlapping write allowed (no spawn-time reject)")
	}
}

func TestParallelReadScoutsAllowedUnderReadCap(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: qReads,
		Limits: func(context.Context, string) (workflowfacts.ParallelTaskLimits, error) {
			return workflowfacts.ParallelTaskLimits{Total: 3, Read: 3, Write: 1}, nil
		},
	}
	readScope := api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"internal/a/**"}}
	readScoutArgs := map[string]any{
		"agent_type": "path-explorer",
		"brief":      testTaskBrief("read scout"),
		"scope":      map[string]any{"mode": "read", "paths": []any{"internal/a/**"}},
	}
	for i := 0; i < 3; i++ {
		gc := observeTaskInFlight(t, ctx, deps, sess, readScoutArgs)
		if evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) || gc.Workers.WorkerSpawnBlocked {
			t.Fatalf("expected read scout %d allowed", i+1)
		}
		_, err := q.Enqueue(ctx, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
			AgentType: "path-explorer",
			Prompt:    "scout",
			Brief:     "fixture",
			Scope:     &readScope,
		})
		testutil.FailErr(t, "Enqueue", err)
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, readScoutArgs)
	if !evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) || !gc.Workers.WorkerSpawnBlocked {
		t.Fatal("expected reject at read cap")
	}
	if gc.Workers.MaxReadWorkers != 3 || gc.Workers.ActiveReadCount != 3 {
		t.Fatalf("read cap facts = %d/%d, want 3/3", gc.Workers.ActiveReadCount, gc.Workers.MaxReadWorkers)
	}
	checkWorkerCapacityPublication(t, gc)
}

func checkWorkerCapacityPublication(t *testing.T, gc *oar.GuardContext) {
	t.Helper()
	ctx := t.Context()
	// Extensions published against the string occurrence field can still
	// compare it with the typed total without relying on stock copy.
	policy, err := loadSessionTestPolicy()
	testutil.FailErr(t, "load session rules", err)
	compat, err := policy.loader.LoadRuleJSON([]byte(`{
		"spec_version":"1.0", "id":"CHECK_DISPATCH_TOTALS", "namespace":"example.capacity",
		"kind":"policy", "on":"coordinator.pre_invoke", "selector":{}, "effect":"block",
		"requires_facts":["paintedwolf.active_count","paintedwolf.active_worker_count"],
		"when":"paintedwolf.active_count == '3' && paintedwolf.active_worker_count == 3",
		"what":"{{ paintedwolf.active_count }}"
	}`))
	testutil.FailErr(t, "load extension using both count contracts", err)
	extension := oar.NewGuardPipeline(oar.NewRuleSet([]*oar.Rule{compat}), policy.loader, oar.NewCounterStore())
	extension.EnableAnchor(oar.AnchorCoordinatorPreInvoke)
	check, err := extension.EvaluateBlock(ctx, oar.AnchorCoordinatorPreInvoke, gc)
	testutil.FailErr(t, "evaluate extension with ledger counts", err)
	if check.Decision == nil || check.Decision.Copy["what"] != "3" {
		t.Fatalf("extension did not see both ledger counts: %+v", check.Decision)
	}

	// Neither occurrence metadata nor a legacy count may displace ledger facts.
	code := policycode.CoordinatorWorkerInFlight.String()
	data := gc.RejectData[code]
	if data["active_count"] != 3 || data["active_worker_count"] != int64(3) {
		t.Fatalf("worker count data = %v", data)
	}
	stock, ok := policy.rules.Get(code)
	if !ok {
		t.Fatalf("stock rule %s is missing", code)
	}
	want := oar.RenderRuleCopy(stock, oarcopy.FactsFromData(data))
	if want["message"] == "" || want["what"] == "" {
		t.Fatalf("dispatch data cannot render stock capacity fields: %v", want)
	}
	gc.ObservationData["active_count"] = 101
	gc.ObservationData["active_worker_count"] = int64(102)
	gc.ObservationData["active_read_count"] = int64(103)
	gc.ObservationData["active_write_count"] = int64(104)
	gc.ObservationData["worker_spawn_blocked"] = false
	result, err := sessionTestOARPipeline(t).EvaluateBlock(ctx, oar.AnchorCoordinatorPreInvoke, gc)
	testutil.FailErr(t, "evaluate dispatch with conflicting diagnostics", err)
	if result.Decision == nil || result.Decision.Code != policycode.CoordinatorWorkerInFlight || !maps.Equal(result.Decision.Copy, want) {
		t.Fatalf("metadata changed the capacity decision: %+v, want %v", result.Decision, want)
	}
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load dispatch formatter", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	formatter := guidance.NewStaticRejectFormatter(cfg)
	formatted, err := formatter.Format(t.Context(), code, result.Decision.Data)
	testutil.FailErr(t, "format dispatch from public data", err)
	block, err := formatter.Parse(formatted)
	testutil.FailErr(t, "parse dispatch block", err)
	if block.What != want["what"] {
		t.Fatalf("stock and public-data formatters disagree about capacity: %v vs %v", block.What, want["what"])
	}
}

func TestObserveCoordinatorTaskRejectsExploreReadonlyOnEmptyRepo(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfig", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-1"),
		RepoKnownEmpty: func(context.Context, string) bool {
			return true
		},
	}

	// Sample agents that resolve to !mutation + project-tree survey (different tool
	// profile ids): the gate follows surface tools, not an agent-id allowlist.
	for _, agentType := range []string{"path-explorer", "plan-reviewer"} {
		surveys, ok := prompts.AgentSurveysProjectTree(agentType)
		if !ok || !surveys {
			t.Fatalf("%s should survey the project tree", agentType)
		}
		capable, ok := prompts.AgentMutationCapable(agentType)
		if !ok || capable {
			t.Fatalf("%s should not be mutation-capable", agentType)
		}
		gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
			"agent_type": agentType,
			"brief":      testTaskBrief("survey empty tree"),
			"scope": map[string]any{
				"mode":  "read",
				"paths": []any{"**"},
			},
		})
		if !evaluateHasCode(t, gc, policycode.RepoEmptyReadOnlyWorker.String()) {
			t.Fatalf("%s: expected %s", agentType, policycode.RepoEmptyReadOnlyWorker)
		}
		if !strings.Contains(formatObserved(t, guidance.NewStaticRejectFormatter(cfg), gc, policycode.RepoEmptyReadOnlyWorker.String()), policycode.RepoEmptyReadOnlyWorker.String()) {
			t.Fatalf("%s: format missing %s", agentType, policycode.RepoEmptyReadOnlyWorker)
		}
	}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("bootstrap empty tree"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"README.md"},
		},
	})
	if evaluateHasCode(t, gc, policycode.RepoEmptyReadOnlyWorker.String()) {
		t.Fatal("implementer must remain allowed on empty repo")
	}
	gc = observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "web-researcher",
		"brief":      testTaskBrief("external docs"),
		"scope": map[string]any{
			"mode": "read",
		},
	})
	if evaluateHasCode(t, gc, policycode.RepoEmptyReadOnlyWorker.String()) {
		t.Fatal("web-researcher must remain allowed on empty repo")
	}
	surveys, ok := prompts.AgentSurveysProjectTree("web-researcher")
	if !ok {
		t.Fatal("web-researcher profile must resolve")
	}
	if surveys {
		t.Fatal("web-researcher must not count as project-tree survey")
	}
}

func TestObserveCoordinatorTaskAllowsMissingSuggestedPath(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-missing-scope",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, "parent-missing-scope")}
	gc := observeTaskInFlight(t, ctx, deps, sess, map[string]any{
		"agent_type": "path-explorer",
		"brief":      testTaskBrief("survey the providers"),
		"scope": map[string]any{
			"mode":  "read",
			"paths": []any{"src/coropa/mcp", "src/coropa/providers"},
		},
	})
	if evaluateHasCode(t, gc, policycode.TaskScopeWriteRequired.String()) || evaluateHasCode(t, gc, policycode.TaskScopeProfileReadOnly.String()) {
		t.Fatal("missing suggested paths must not block dispatch")
	}
}

func resolveObservedTask(t *testing.T, args map[string]any) workeradmission.TaskIdentity {
	t.Helper()
	args = maps.Clone(args)
	args["brief"] = map[string]any{"goal": "work", "done_when": []any{"done"}}
	identity, err := (workeradmission.TaskIdentityResolver{}).Resolve(t.Context(), "parent-1", args)
	testutil.FailErr(t, "resolve observed task", err)
	return identity
}

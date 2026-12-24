package worker_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTaskToolWorkflowWorkSuppliesOmittedFields(t *testing.T) {
	var enqueued api.WorkerTask
	var boundWorkID string
	dir := t.TempDir()
	sqlDB := taskStore(t, dir)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-1", "parent-1", testdbseed.DefaultProjectID)
	reg := taskTool(t, sqlDB, capture(&enqueued), worker.TaskToolDeps{
		WorkflowWork: func(_ context.Context, _ string, workID string) (spawn.WorkflowWork, bool, error) {
			if workID != "leg-2" {
				return spawn.WorkflowWork{}, false, nil
			}
			return spawn.WorkflowWork{
				RunID: "run-1", Phase: "execute", AgentType: "repo-researcher",
				Scope: &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"internal/**"}},
			}, true, nil
		},
		Workflow: bindWorkflow(func(_ context.Context, _ tools.ToolContext, workID string, _ *api.WorkerTask) error {
			boundWorkID = workID
			return nil
		}),
	})
	_, err := reg.Run(t.Context(), "task", map[string]any{
		"brief": taskBrief("trace the subsystem"), "workflow_work_id": "leg-2",
	}, toolContext("parent-1", dir))
	testutil.FailErr(t, "dispatch a planned leg by id", err)
	if enqueued.AgentType != "repo-researcher" || boundWorkID != "leg-2" {
		t.Fatalf("task = %+v bound=%q want the leg's agent", enqueued, boundWorkID)
	}
	if paths := enqueued.EffectiveScope().Paths; len(paths) != 1 || paths[0] != "internal/**" {
		t.Fatalf("scope paths = %v want the leg's", paths)
	}
}

// taskStore is a store whose project has root r1 at dir and holds the
// given coordinator sessions.
func taskStore(t *testing.T, dir string, sessions ...string) *db.Store {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "task.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "r1", dir)
	for _, id := range sessions {
		testdbseed.InsertSession(t, sqlDB, id, testdbseed.DefaultProjectID)
	}
	return sqlDB
}

func promptIsGoal(_ context.Context, _ tools.ToolContext, _ string, brief api.WorkerTaskCharter, _ *api.WorkerTask, _ *reviewcoverage.Binding) (string, error) {
	return brief.Goal, nil
}

// taskTool registers the task tool over sqlDB's queue and worker records;
// wrap observes the queue.
func taskTool(t *testing.T, sqlDB *db.Store, wrap func(worker.WorkerQueue) worker.WorkerQueue, deps worker.TaskToolDeps) *tools.DefaultRegistry {
	t.Helper()
	services := worker.NewSQLServices(sqlDB, 4)
	var queue worker.WorkerQueue = services.Queue
	if wrap != nil {
		queue = wrap(queue)
	}
	deps.Queue, deps.WorkerRecords = queue, workerrecords.New(sqlDB)
	deps.Reviews = &workerops.Service{Reader: workerops.Reader{Records: deps.WorkerRecords, Jobs: services.Tasks}}
	if deps.Agents == nil {
		deps.Agents = orchestrationtest.Registry(t)
	}
	deps.Workers = worker.DefaultWorkersConfig()
	if deps.Plan == nil {
		deps.Plan = plantest.New(t, plantest.Deps(deps.WorkerRecords))
	}
	if deps.CoordinationGate == nil {
		deps.CoordinationGate = admissiontest.Allow()
	}
	if deps.ComposePrompt == nil {
		deps.ComposePrompt = promptIsGoal
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register task tool", worker.RegisterTaskTool(reg, deps))
	return reg
}

func capture(out *api.WorkerTask) func(worker.WorkerQueue) worker.WorkerQueue {
	return func(q worker.WorkerQueue) worker.WorkerQueue { return &captureQueue{WorkerQueue: q, out: out} }
}

func taskBrief(goal string) map[string]any {
	return map[string]any{"goal": goal, "done_when": []any{"Return grounded results."}}
}

type captureQueue struct {
	worker.WorkerQueue
	out *api.WorkerTask
}

func (c *captureQueue) InsertTaskTx(ctx context.Context, tx *sql.Tx, task api.WorkerTask) error {
	*c.out = task
	return c.WorkerQueue.InsertTaskTx(ctx, tx, task)
}

func TestTaskToolDraftScratchSpawnsImplementerWithWorkspacePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var enqueued api.WorkerTask
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "task.db")
	projReg := project.NewSQLRegistry(sqlDB)
	p, err := projReg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "projReg.Create failed", err)
	scratch := project.PrimaryRootPath(p)
	roots := project.RootRefsFrom(p)
	if len(roots) != 1 {
		t.Fatalf("len(roots) = %d want 1", len(roots))
	}
	testdbseed.InsertSession(t, sqlDB, "parent-draft", p.ID)
	reg := taskTool(t, sqlDB, capture(&enqueued), worker.TaskToolDeps{})
	exec := toolexecution.NewExecutor(nil, reg, "coordinator")
	_, err = exec.Invoke(ctx, "task", map[string]any{
		"agent_type": "implementer",
		"brief":      taskBrief("ship core module"),
		"scope":      map[string]any{"mode": "write", "paths": []any{"src"}},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "parent-draft",
		ProjectID: p.ID, ToolCallID: "call-draft"}, Source: tools.InvocationSource{Roots: roots,
		ActiveRootID: roots[0].ID},
	})
	testutil.FailErr(t, "task implementer on draft scratch", err)
	if enqueued.WorkspacePath != scratch {
		t.Fatalf("workspace_path = %q want %q", enqueued.WorkspacePath, scratch)
	}
	if enqueued.AgentType != "implementer" {
		t.Fatalf("agent_type = %q want implementer", enqueued.AgentType)
	}
}

func TestTaskToolFreshDispatchRequiresAgentType(t *testing.T) {
	dir := t.TempDir()
	reg := taskTool(t, taskStore(t, dir, "p"), nil, worker.TaskToolDeps{})
	_, err := reg.Run(t.Context(), "task", map[string]any{
		"brief": taskBrief("new work"),
	}, toolContext("p", dir))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("err = %v want TOOL_ARGS_INVALID", err)
	}
	reason, _ := reject.Data["reason"].(string)
	if !strings.Contains(reason, "agent_type") {
		t.Fatalf("reason = %q want agent_type", reason)
	}
}

func TestTaskToolCapsAggregateBriefText(t *testing.T) {
	dir := t.TempDir()
	reg := taskTool(t, taskStore(t, dir, "parent-1"), nil, worker.TaskToolDeps{})
	exec := toolexecution.NewExecutor(nil, reg, "coordinator")
	_, err := exec.Invoke(context.Background(), "task", map[string]any{
		"agent_type": "implementer",
		"brief": map[string]any{
			"goal":      strings.Repeat("x", spawn.MaxTaskCharterRunes),
			"done_when": []any{"done"},
		},
	}, toolContext("parent-1", dir))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid || reject.Data["max_runes"] != spawn.MaxTaskCharterRunes {
		t.Fatalf("err = %v want aggregate brief cap reject", err)
	}

	tooManyFacts := make([]any, spawn.MaxTaskCharterItems+1)
	for i := range tooManyFacts {
		tooManyFacts[i] = "f"
	}
	_, err = exec.Invoke(context.Background(), "task", map[string]any{
		"agent_type": "implementer",
		"brief": map[string]any{
			"goal":        "short goal",
			"known_facts": tooManyFacts,
			"done_when":   []any{"done"},
		},
	}, toolContext("parent-1", dir))
	reject = toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid || reject.Data["field"] != "brief.known_facts" || reject.Data["max_items"] != spawn.MaxTaskCharterItems {
		t.Fatalf("err = %v want brief_list_too_long reject naming brief.known_facts and max_items", err)
	}
}

var toolCalls atomic.Int64

// toolContext is one coordinator tool call in a project rooted at dir.
func toolContext(sessionID, dir string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	call := "call-" + strconv.FormatInt(toolCalls.Add(1), 10)
	return tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: call}, Source: tools.InvocationSource{Roots: roots, ActiveRootID: "r1"}}
}

func TestTaskToolDispatchWriteScopeInsideLinkedWorktree(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "worktree")
	testutil.FailErr(t, "mkdir worktree/pkg", os.MkdirAll(filepath.Join(wt, "pkg"), 0o755))
	testutil.FailErr(t, "write worktree .git", os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /real/repo/.git/worktrees/wt\n"), 0o644))
	testutil.FailErr(t, "write worktree file", os.WriteFile(filepath.Join(wt, "pkg", "a.go"), []byte("package pkg\n"), 0o644))

	var enqueued api.WorkerTask
	reg := taskTool(t, taskStore(t, root, "parent-wt"), capture(&enqueued), worker.TaskToolDeps{})

	rawReceipt, err := reg.Run(t.Context(), "task", map[string]any{
		"agent_type": "implementer",
		"brief":      taskBrief("update pkg/a.go in linked worktree"),
		"scope":      map[string]any{"mode": "write", "paths": []any{"worktree/pkg/a.go"}},
	}, toolContext("parent-wt", root))
	testutil.FailErr(t, "dispatch write leg in linked worktree", err)

	checkScope := func(mode api.TaskScopeMode) {
		t.Helper()
		if scope := enqueued.EffectiveScope(); scope.Mode != mode || !slices.Equal(scope.Paths, []string{"worktree/pkg/a.go"}) {
			t.Fatalf("queued scope=%+v, want %s for the linked file", scope, mode)
		}
	}
	checkScope(api.TaskScopeModeWrite)

	var receipt map[string]any
	testutil.FailErr(t, "decode dispatch receipt", json.Unmarshal([]byte(rawReceipt), &receipt))
	if receipt["linked_checkout"] != true || receipt["vcs_access"] != false {
		t.Fatalf("expected dispatch receipt to report linked_checkout=true and vcs_access=false, got: %#v", receipt)
	}
	note, _ := receipt["vcs_note"].(string)
	if strings.TrimSpace(note) == "" || receipt["workspace_kind"] != "private_snapshot" {
		t.Fatalf("expected dispatch receipt vcs_note, got: %#v", receipt)
	}

	// Read-scoped leg in the same linked worktree does not set the write-isolation fact.
	rawReadReceipt, err := reg.Run(t.Context(), "task", map[string]any{
		"agent_type": "repo-researcher",
		"brief":      taskBrief("inspect git history in linked worktree"),
		"scope":      map[string]any{"mode": "read", "paths": []any{"worktree/pkg/a.go"}},
	}, toolContext("parent-wt", root))
	testutil.FailErr(t, "dispatch read leg in linked worktree", err)
	checkScope(api.TaskScopeModeRead)
	var readReceipt map[string]any
	testutil.FailErr(t, "decode read dispatch receipt", json.Unmarshal([]byte(rawReadReceipt), &readReceipt))
	if readReceipt["workspace_kind"] != "primary" {
		t.Fatalf("unexpected read workspace: %v", readReceipt)
	}
	for _, key := range []string{"linked_checkout", "vcs_access", "vcs_note"} {
		if _, has := readReceipt[key]; has {
			t.Fatalf("read receipt includes write restriction %s: %v", key, readReceipt)
		}
	}
}

type coordinationGateHarness struct {
	sqlDB          *db.Store
	services       worker.SQLServices
	records        *workerrecords.Store
	reg            *tools.DefaultRegistry
	rootDir        string
	denied         bool
	workerHasCoord bool
}

func newCoordinationGateHarness(t *testing.T) *coordinationGateHarness {
	t.Helper()
	h := &coordinationGateHarness{
		sqlDB:          testdbfixture.Open(t, "coord-gate.db"),
		rootDir:        t.TempDir(),
		workerHasCoord: true,
	}
	testdbseed.InsertSession(t, h.sqlDB, "coord-sess", testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRootWithID(t, h.sqlDB, testdbseed.DefaultProjectID, "root-1", h.rootDir)

	boundary := sandbox.NewBoundary(sandbox.Config{}, nil)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		workerRecords := []recordrelations.Kind{recordrelations.SessionKind}
		if h.workerHasCoord {
			workerRecords = []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind}
		}
		return []sandbox.ToolProfile{
			{ID: "coordinator", Tools: map[string]bool{"task": true, "instruct_worker": true}, Records: recordrelations.Kinds()},
			{ID: "coord_no_records", Tools: map[string]bool{"task": true, "instruct_worker": true}, Records: []recordrelations.Kind{recordrelations.SessionKind}},
			{ID: "explore_readonly", Tools: map[string]bool{"command": true}, Records: workerRecords},
		}
	})
	t.Cleanup(func() { boundary.SetProfileSource(nil) })
	regAgents := orchestrationtest.Registry(t)

	gate := &workeradmission.CoordinationRecordsGate{
		ProfileAllowsCoordination: func(ctx context.Context, sessionID, profileID string) (bool, bool) {
			reach, ok := boundary.ProfileRecordsReach(ctx, sessionID, profileID, recordrelations.Topology{})
			if !ok {
				return false, false
			}
			return reach.AllowedKind(recordrelations.CoordinationKind), true
		},
		ResolveAgentProfile: func(agentType string) (string, bool) {
			def, gErr := regAgents.Get(agentType)
			if gErr != nil {
				return "", false
			}
			return def.ToolProfile, def.ToolProfile != ""
		},
		CheckRuleDenial: func(context.Context, string, string, string) (*workeradmission.CoordinationRuleDenial, error) {
			if !h.denied {
				return nil, nil
			}
			return &workeradmission.CoordinationRuleDenial{
				Category: "records",
				Pattern:  "coordination",
				UnitID:   "approvals/rules/deny-coordination",
				Scope:    "project",
			}, nil
		},
	}

	h.services = worker.NewSQLServices(h.sqlDB, 4)
	h.records = workerrecords.New(h.sqlDB)
	ops := &workerops.Service{
		Reader:           workerops.Reader{Records: h.records, Jobs: h.services.Tasks},
		Agents:           func(string) (bool, bool) { return false, true },
		Release:          h.services.Queue.ReleaseAdmitted,
		WakeParked:       func(context.Context, string) error { return nil },
		CoordinationGate: gate,
	}
	plan := plantest.New(t, plantest.Deps(h.records))
	h.reg = tools.NewDefaultRegistry()
	testutil.FailErr(t, "register task", worker.RegisterTaskTool(h.reg, worker.TaskToolDeps{
		Queue:            h.services.Queue,
		Agents:           regAgents,
		Workers:          worker.DefaultWorkersConfig(),
		WorkerRecords:    h.records,
		Reviews:          ops,
		Plan:             plan,
		CoordinationGate: gate,
		ComposePrompt:    promptIsGoal,
	}))
	testutil.FailErr(t, "register worker tools", worker.RegisterWorkerTools(h.reg, worker.WorkerToolDeps{
		Ops:           ops,
		Queue:         h.services.Queue,
		Tasks:         h.services.Tasks,
		Workers:       worker.DefaultWorkersConfig(),
		Plan:          plan,
		ComposePrompt: promptIsGoal,
	}))
	return h
}

func (h *coordinationGateHarness) toolCtx(profile, callID string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID:  testdbseed.DefaultProjectID,
			SessionID:  "coord-sess",
			ToolCallID: callID,
			Agent:      profile,
		},
		Source: tools.InvocationSource{
			ActiveRootID: "root-1",
			Roots:        []projectroot.RootRef{{ID: "root-1", Label: "root", Path: h.rootDir, IsPrimary: true}},
		},
	}
}

func TestTaskAndInstructWorkerRefusedUnderCoordinationDenyRuleAndProfileOmission(t *testing.T) {
	ctx := t.Context()
	h := newCoordinationGateHarness(t)

	// 1. Coordinator profile omitting coordination is refused on task.
	_, err := h.reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-bad-coord",
		"brief":      taskBrief("Inspect code"),
		"scope":      map[string]any{"mode": "read"},
	}, h.toolCtx("coord_no_records", "call-1"))
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.CoordinationRecordsProfileRequired {
		t.Fatalf("task with coord_no_records = %v, want %s", err, policycode.CoordinationRecordsProfileRequired)
	}

	// 2. Worker profile omitting coordination is refused on task.
	h.workerHasCoord = false
	_, err = h.reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-bad-worker",
		"brief":      taskBrief("Inspect code"),
		"scope":      map[string]any{"mode": "read"},
	}, h.toolCtx("coordinator", "call-2"))
	if !errors.As(err, &rej) || rej.Code != policycode.CoordinationRecordsProfileRequired || rej.Data["records_profile"] != "explore_readonly" {
		t.Fatalf("task with explore_readonly omitting coordination = %v, want %s for explore_readonly", err, policycode.CoordinationRecordsProfileRequired)
	}
	h.workerHasCoord = true

	// 3. Valid coordinator + worker starts cleanly when no deny rule is active.
	_, err = h.reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-live",
		"brief":      taskBrief("Inspect code"),
		"scope":      map[string]any{"mode": "read"},
	}, h.toolCtx("coordinator", "call-3"))
	testutil.FailErr(t, "start w-live", err)

	// Record an unread worker message while the worker is running.
	coordActor := workerrecords.Actor{SessionID: "coord-sess", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-sess"}
	wRec, err := h.records.Resolve(ctx, coordActor, "w-live")
	testutil.FailErr(t, "resolve w-live", err)
	childID := wRec.ChildSessionID
	if childID == "" {
		childID = "child-live"
		testdbseed.InsertChildSession(t, h.sqlDB, childID, "coord-sess")
		_, err = h.sqlDB.ExecContext(ctx, `UPDATE workers SET child_session_id = ? WHERE id = ?`, childID, wRec.ID)
		testutil.FailErr(t, "bind child session for w-live", err)
	}
	workerActor := workerrecords.Actor{SessionID: childID, Role: workerrecords.RoleWorker, PrincipalID: childID}
	_, err = h.records.AppendMessage(ctx, workerActor, workerrecords.Op{ID: "msg-1"}, wRec.ID, workerrecords.MessageSpec{Body: "Finding ready."})
	testutil.FailErr(t, "append worker message", err)

	// 4. Enable records deny rule on coordination while w-live is running.
	h.denied = true

	// New task is refused with COORDINATION_RECORDS_DENIED naming the rule.
	_, err = h.reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "w-blocked",
		"brief":      taskBrief("Second worker"),
		"scope":      map[string]any{"mode": "read"},
	}, h.toolCtx("coordinator", "call-4"))
	if !errors.As(err, &rej) || rej.Code != policycode.CoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/deny-coordination" {
		t.Fatalf("task under deny rule = %v, want %s naming rule", err, policycode.CoordinationRecordsDenied)
	}

	// Instructing the running worker is refused with COORDINATION_RECORDS_DENIED naming the rule.
	_, err = h.reg.Run(ctx, "instruct_worker", map[string]any{
		"worker":       "w-live",
		"instructions": "Continue with phase 2.",
	}, h.toolCtx("coordinator", "call-5"))
	if !errors.As(err, &rej) || rej.Code != policycode.CoordinationRecordsDenied || rej.Data["rule_id"] != "approvals/rules/deny-coordination" || rej.Data["worker"] != "w-live" {
		t.Fatalf("instruct_worker under deny rule = %v, want %s naming rule and worker", err, policycode.CoordinationRecordsDenied)
	}

	// Running round is untouched and unread messages remain preserved.
	running, err := h.services.Tasks.ListBySession(ctx, testdbseed.DefaultProjectID, "coord-sess", api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusHeld)
	testutil.FailErr(t, "list running tasks", err)
	if len(running) != 1 {
		t.Fatalf("running tasks after deny rule = %d, want 1 untouched running round", len(running))
	}
	msgs, err := h.records.Messages.History(ctx, coordActor, wRec.ID, 0, 100)
	testutil.FailErr(t, "list worker messages", err)
	foundWorkerMsg := false
	for _, m := range msgs {
		if m.Body == "Finding ready." {
			foundWorkerMsg = true
		}
	}
	if !foundWorkerMsg {
		t.Fatalf("unread worker message lost after deny rule: %+v", msgs)
	}
}

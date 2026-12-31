package workerplan_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerplan"
)

const featurePlan = ".lycaon/plans/feature.md"

const featureTasks = `[
	{"id":"leg-1","title":"Schema","files":["internal/db/a.go"]},
	{"id":"leg-2","title":"Service","files":["internal/svc/b.go"],"depends_on":["leg-1"]},
	{"id":"leg-3","title":"Extra","files":["internal/extra/c.go"]}
]`

func TestPlanningIsRefusedUntilTheBlueprintIsApprovedAndReady(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, featureTasks)

	_, err := env.plan(t, "missing", ".lycaon/plans/absent.md")
	wantReject(t, err, "blueprint_not_found")
	_, err = env.plan(t, "no-path", " ")
	wantReject(t, err, "blueprint_path_required")

	env.approvals.approved = false
	_, err = env.plan(t, "unapproved", featurePlan)
	wantReject(t, err, "plan_not_approved")

	env.approvals.approved, env.ready.ready = true, false
	_, err = env.plan(t, "unready", featurePlan)
	wantReject(t, err, "implement_workflow_not_ready")

	workers, err := env.records.Workers(t.Context(), env.coord)
	testutil.FailErr(t, "workers", err)
	if len(workers) != 0 {
		t.Fatalf("refused planning created %d workers", len(workers))
	}
}

// Planning refuses a task whose brief dispatch would refuse, before it creates
// any worker.
func TestPlanningRefusesTaskBriefsDispatchWouldRefuse(t *testing.T) {
	many := func(n int) []string {
		checks := make([]string, n)
		for i := range checks {
			checks[i] = "go test"
		}
		return checks
	}
	for _, tc := range []struct {
		name, title, reason, limit string
		verify                     []string
		max                        int
	}{
		{name: "too many criteria", title: "Schema", verify: many(spawn.MaxTaskCharterItems), reason: "brief_list_too_long", limit: "max_items", max: spawn.MaxTaskCharterItems},
		{name: "too much text", title: strings.Repeat("x", spawn.MaxTaskCharterRunes+1), reason: "brief_too_long", limit: "max_runes", max: spawn.MaxTaskCharterRunes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPlanEnv(t)
			tasks, err := json.Marshal([]map[string]any{
				{"id": "leg-1", "title": "Service", "files": []string{"internal/svc/b.go"}},
				{"id": "leg-2", "title": tc.title, "files": []string{"internal/db/a.go"}, "verify": tc.verify},
			})
			testutil.FailErr(t, "marshal tasks", err)
			env.blueprintWith(featurePlan, string(tasks))
			_, err = env.plan(t, "op-refused", featurePlan)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Data["reason"] != tc.reason || reject.Data["task"] != "leg-2" || reject.Data[tc.limit] != tc.max {
				t.Fatalf("err = %v, want %s for leg-2 with %s", err, tc.reason, tc.limit)
			}
			workers, err := env.records.Workers(t.Context(), env.coord)
			testutil.FailErr(t, "workers", err)
			if len(workers) != 0 {
				t.Fatalf("refused planning created %d workers", len(workers))
			}
		})
	}
}

func TestPlanningCreatesOneWorkerPerTaskWithItsPrerequisites(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, featureTasks)

	seeded, err := env.plan(t, "op-1", featurePlan)
	testutil.FailErr(t, "plan", err)
	if seeded.BaseSHA != "abc1234" || len(seeded.Legs) != 3 {
		t.Fatalf("seeded = %+v", seeded)
	}
	for i, want := range []struct {
		work  string
		after []string
	}{{"leg-1", nil}, {"leg-2", []string{"leg-1"}}, {"leg-3", nil}} {
		leg := seeded.Legs[i]
		if leg.WorkID != want.work || leg.Worker != want.work || leg.State != "planned" || !slices.Equal(leg.AfterWorkers, want.after) {
			t.Fatalf("leg %d = %+v, want %s after %v", i, leg, want.work, want.after)
		}
	}

	again, err := env.plan(t, "op-2", featurePlan)
	testutil.FailErr(t, "plan again", err)
	workers, err := env.records.Workers(t.Context(), env.coord)
	testutil.FailErr(t, "workers", err)
	if len(workers) != 3 || again.BlueprintRevision != seeded.BlueprintRevision || len(again.Withdrawn) != 0 {
		t.Fatalf("planning twice left %d workers, result %+v", len(workers), again)
	}
}

func TestPlanningRetryRestoresMissingWorkerOrderAfterInterruptedFirstPass(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, featureTasks)

	first, err := env.plan(t, "op-1", featurePlan)
	testutil.FailErr(t, "initial plan", err)
	// Simulate an interrupted first pass where leg-2 was created at the target
	// revision before its dependency update committed.
	_, err = env.db.ExecContext(t.Context(), `DELETE FROM worker_dependencies`)
	testutil.FailErr(t, "clear dependencies", err)

	retried, err := env.plan(t, "op-2", featurePlan)
	testutil.FailErr(t, "retry plan", err)
	if retried.BlueprintRevision != first.BlueprintRevision {
		t.Fatalf("revision = %q want %q", retried.BlueprintRevision, first.BlueprintRevision)
	}
	leg1, err := env.records.Resolve(t.Context(), env.coord, "leg-1")
	testutil.FailErr(t, "resolve leg-1", err)
	leg2, err := env.records.Resolve(t.Context(), env.coord, "leg-2")
	testutil.FailErr(t, "resolve leg-2", err)
	deps, err := env.records.Dependencies(t.Context(), env.coord, leg2.ID)
	testutil.FailErr(t, "leg-2 dependencies", err)
	if len(deps) != 1 || deps[0].ProducerWorkerID != leg1.ID {
		t.Fatalf("leg-2 dependencies after retry = %+v, want producer %s", deps, leg1.ID)
	}
}

func TestRevisedBlueprintRestagesUnstartedWorkersAndLeavesStartedOnes(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, featureTasks)
	_, err := env.plan(t, "op-1", featurePlan)
	testutil.FailErr(t, "plan", err)

	planned, err := env.records.ByBlueprint(t.Context(), env.coord, featurePlan)
	testutil.FailErr(t, "by blueprint", err)
	for _, w := range planned {
		if w.WorkflowWorkID == "leg-1" {
			env.startRound(t, w.ID, "job-leg-1")
			env.settleRound(t, "job-leg-1")
		}
	}

	env.blueprintWith(featurePlan, `[
		{"id":"leg-1","title":"Schema, edited after it ran","files":["internal/db/other.go"]},
		{"id":"leg-2","title":"Service","files":["internal/svc/b2.go"],"depends_on":["leg-1"]}
	]`)
	revised, err := env.plan(t, "op-2", featurePlan)
	testutil.FailErr(t, "revise", err)

	if !slices.Equal(revised.Withdrawn, []string{"leg-3"}) {
		t.Fatalf("withdrawn = %v, want the dropped task's worker", revised.Withdrawn)
	}
	if leg := revised.Legs[0]; leg.State != "completed" || !slices.Equal(leg.Files, []string{"internal/db/a.go"}) {
		t.Fatalf("a worker that ran was restaged: %+v", leg)
	}
	if leg := revised.Legs[1]; leg.State != "planned" || !slices.Equal(leg.Files, []string{"internal/svc/b2.go"}) {
		t.Fatalf("an unstarted worker kept its old task: %+v", leg)
	}

	names, err := env.svc.PlanWorkers(t.Context(), env.coord.SessionID, featurePlan)
	testutil.FailErr(t, "plan workers", err)
	if len(names) != 2 || !names["leg-1"] || !names["leg-2"] {
		t.Fatalf("plan workers = %v, want the two open legs", names)
	}
	other, err := env.svc.PlanWorkers(t.Context(), env.coord.SessionID, "feature.md")
	testutil.FailErr(t, "plan workers by another path", err)
	if len(other) != 0 {
		t.Fatalf("a different path matched this plan's workers: %v", other)
	}
}

func TestPlanningUnderAWorkflowRunBindsWorkersToIt(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, featureTasks)
	_, err := env.plan(t, "before-run", featurePlan)
	testutil.FailErr(t, "plan without a run", err)

	env.workflowRun(t, "run-1", "implement")
	seeded, err := env.plan(t, "under-run", featurePlan)
	testutil.FailErr(t, "plan under a run", err)
	if seeded.WorkflowRunID != "run-1" || seeded.WorkflowPhase != "implement" {
		t.Fatalf("seeded = %+v", seeded)
	}
	planned, err := env.records.ByBlueprint(t.Context(), env.coord, featurePlan)
	testutil.FailErr(t, "by blueprint", err)
	for _, w := range planned {
		if w.WorkflowRunID != "run-1" || w.WorkflowPhase != "implement" {
			t.Fatalf("worker %s stayed outside the run: %+v", w.Name, w)
		}
	}
}

func TestMalformedBlueprintIsRefusedWithItsGraphReason(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, `[{"id":"a","files":["a.go"],"depends_on":["missing"]}]`)
	_, err := env.plan(t, "op-1", featurePlan)
	data := wantReject(t, err, "dependency_unknown")
	if data["task"] != "a" || data["other_task"] != "missing" || data["blueprint_path"] != featurePlan {
		t.Fatalf("rejection data = %v", data)
	}
}

func TestOnlyTheCoordinatorPlansFromABlueprint(t *testing.T) {
	env := newPlanEnv(t)
	env.blueprintWith(featurePlan, featureTasks)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", workerplan.RegisterPlanFromBlueprintTool(reg, env.svc))
	args := map[string]any{"blueprint_path": featurePlan}

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "tool profiles", err)
	coordinatorProfile := ""
	for _, profile := range append([]sandbox.ToolProfile{{ID: ""}}, profiles...) {
		if agentdef.ToolProfileServesRole(profile.ID, agentdef.TopologyRoleCoordinator) {
			coordinatorProfile = profile.ID
			_, err := reg.Run(t.Context(), "plan_from_blueprint", args, tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "child-1", ParentSessionID: env.coord.SessionID, Agent: profile.ID},
			})
			wantReject(t, err, "coordinator_only")
			continue
		}
		_, err := reg.Run(t.Context(), "plan_from_blueprint", args, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: env.coord.SessionID, ProjectID: testdbseed.DefaultProjectID, Agent: profile.ID},
		})
		wantReject(t, err, "coordinator_only")
	}
	if coordinatorProfile == "" {
		t.Fatal("no tool profile serves the coordinator role")
	}

	raw, err := reg.Run(t.Context(), "plan_from_blueprint", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: env.coord.SessionID, ProjectID: testdbseed.DefaultProjectID, Agent: coordinatorProfile, ToolCallID: "call-1"},
	})
	testutil.FailErr(t, "coordinator call", err)
	var seeded workerplan.SeedResult
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &seeded))
	if len(seeded.Legs) != 3 {
		t.Fatalf("seeded = %+v", seeded)
	}
}

func TestAPlanServiceNeedsEveryCollaborator(t *testing.T) {
	env := newPlanEnv(t)
	for name, drop := range map[string]func(*workerplan.Deps){
		"Records":       func(d *workerplan.Deps) { d.Records = nil },
		"Plans":         func(d *workerplan.Deps) { d.Plans = nil },
		"Approvals":     func(d *workerplan.Deps) { d.Approvals = nil },
		"WorkflowReady": func(d *workerplan.Deps) { d.WorkflowReady = nil },
		"Runs":          func(d *workerplan.Deps) { d.Runs = nil },
		"ActiveRuns":    func(d *workerplan.Deps) { d.ActiveRuns = nil },
		"HeadSHA":       func(d *workerplan.Deps) { d.HeadSHA = nil },
		"GitDiff":       func(d *workerplan.Deps) { d.GitDiff = nil },
		"Checks":        func(d *workerplan.Deps) { d.Checks = nil },
		"Jobs":          func(d *workerplan.Deps) { d.Jobs = nil },
		"Security":      func(d *workerplan.Deps) { d.Security = nil },
		"HostDataDir":   func(d *workerplan.Deps) { d.HostDataDir = nil },
	} {
		deps := env.deps()
		drop(&deps)
		if svc, err := workerplan.New(deps); svc != nil || !errors.Is(err, workerplan.ErrIncomplete) {
			t.Fatalf("New without %s = (%v, %v), want ErrIncomplete", name, svc, err)
		}
	}
}

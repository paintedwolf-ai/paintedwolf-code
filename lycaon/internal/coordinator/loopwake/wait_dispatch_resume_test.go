package loopwake

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func TestDurableWaitResumePreservesWorkerSubscription(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(map[bool]string{false: "interrupted", true: "expired"}[expired], func(t *testing.T) {
			const id = "worker-resume"
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
			store := &awaitstore.Store{DB: database}
			_, err := store.Arm(t.Context(), awaitstore.Lease{
				SessionID: id, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "prior-readiness", ProfileID: "coordinator",
				Deadline: time.Now().UTC().Add(time.Hour), LoopbackPorts: []uint16{3001},
				Conditions: []awaitstore.Condition{{Kind: "port_ready", Host: "localhost", Port: 3001}},
			})
			testutil.FailErr(t, "arm prior readiness wait", err)
			testutil.FailErr(t, "interrupt prior readiness wait", store.RetireSession(t.Context(), id, "interrupted", "session interruption"))
			loop := NewLoopEngine()
			loop.SetDeps(busyWaitLoopDeps())
			t.Cleanup(func() { loop.ForgetSession(context.Background(), id) })
			deadline := time.Now().UTC().Add(7 * time.Minute)
			loop.Waits.EnterSleep(t.Context(), id, deadline, "waiting for workers", DefaultCoordinatorWaitTriggers(false), nil, SleepMoverHost, SleepHoldExplicitWait)
			loop.Waits.BreakSleep(t.Context(), id, "worker.budget.requested", !expired)
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register durable wait", RegisterWaitTool(registry, loop.Subscriptions, WaitToolDeps{Store: store, RuntimeContext: t.Context(), WorkerKnown: func(context.Context, string, string) (bool, error) { return true, nil }}))
			before := time.Now().UTC()
			args := map[string]any{"resume": true}
			if expired {
				args["timeout_ms"] = 300_000
			}
			out, err := registry.Run(t.Context(), "wait", args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: id, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "resume-call", Agent: "coordinator"}})
			testutil.FailErr(t, "resume worker wait", err)
			var result WaitToolResult
			testutil.FailErr(t, "decode wait", json.Unmarshal([]byte(out), &result))
			if !hasWaitTrigger(waitSubscriptionForTest(loop.Subscriptions, id), WaitTriggerNextWorkerDone) {
				t.Fatal("durable resume lost the worker subscription")
			}
			lease, ok, err := store.ForSession(t.Context(), id)
			testutil.FailErr(t, "read resumed lease", err)
			if !ok || len(lease.Conditions) == 0 || lease.Conditions[0].Kind != "next_worker_done" {
				t.Fatalf("resumed subscription was not persisted: %+v", lease)
			}
			want := deadline
			if expired {
				want = before.Add(5 * time.Minute)
			}
			if lease.Deadline.Before(want.Add(-time.Second)) || lease.Deadline.After(want.Add(time.Second)) || result.Resumed == expired {
				t.Fatalf("deadline=%v resumed=%v want deadline=%v resumed=%v", lease.Deadline, result.Resumed, want, !expired)
			}
		})
	}
}

func TestWaitResumeRechecksLoopbackAuthority(t *testing.T) {
	for _, remaining := range []time.Duration{time.Hour, -time.Minute} {
		t.Run(remaining.String(), func(t *testing.T) {
			const id = "readiness-resume"
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
			store := &awaitstore.Store{DB: database}
			_, err := store.Arm(t.Context(), awaitstore.Lease{
				SessionID: id, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "readiness-call", ProfileID: "coordinator",
				Deadline: time.Now().UTC().Add(remaining), LoopbackPorts: []uint16{3001},
				Conditions: []awaitstore.Condition{{Kind: "port_ready", Host: "localhost", Port: 3001}},
			})
			testutil.FailErr(t, "arm readiness wait", err)
			testutil.FailErr(t, "interrupt readiness wait", store.RetireSession(t.Context(), id, "interrupted", "session interruption"))
			loop := NewLoopEngine()
			loop.SetDeps(busyWaitLoopDeps())
			t.Cleanup(func() { loop.ForgetSession(context.Background(), id) })
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register wait", RegisterWaitTool(registry, loop.Subscriptions, WaitToolDeps{Store: store, RuntimeContext: t.Context(), WorkerKnown: func(context.Context, string, string) (bool, error) { return true, nil }}))
			_, err = registry.Run(t.Context(), "wait", map[string]any{"resume": true}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: id, ProjectID: testdbseed.DefaultProjectID, Agent: "coordinator", ToolCallID: "resume-call"}})
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.SandboxTryLoopbackConnect {
				t.Fatalf("resume must review restored local access: %v", err)
			}
			if loop.Waits.IsSleeping(id) {
				t.Fatal("rejected resume armed a new wait")
			}
		})
	}
}

func advisedWaitArgs(t *testing.T, workerName, jobID string) map[string]any {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1},
		prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	testutil.FailErr(t, "load coordinator profile", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	advice, err := engine.Render(t.Context(), "partials/coordinator-needs-decision-resume.md", reader.Facts())
	testutil.FailErr(t, "render decision guidance", err)

	// Bind the same worker argument used by answer_decision. Decode the entire
	// wait argument so the tool sees the actual condition and handle list.
	_, answer, _ := strings.Cut(advice, "answer_decision(worker=")
	worker, _, found := strings.Cut(answer, ",")
	if !found || worker == "" {
		t.Fatal("missing worker argument in rendered answer_decision call")
	}
	_, wait, _ := strings.Cut(advice, "wait(")
	call, _, found := strings.Cut(wait, ")")
	key, value, assigned := strings.Cut(call, "=")
	if !found || !assigned {
		t.Fatalf("missing wait argument in rendered call %q", call)
	}
	value = strings.NewReplacer("<worker-job-id>", jobID, worker, workerName).Replace(value)
	var arg any
	testutil.FailErr(t, "decode advised wait argument", yaml.Unmarshal([]byte(value), &arg))
	return map[string]any{strings.TrimSpace(key): arg}
}

const parkedWorkerJob = "parked-job"

// parkedWorkerFixture is one worker round whose session parks its calls.
type parkedWorkerFixture struct {
	*parkFixture
	records     *workerrecords.Store
	coord       workerrecords.Actor
	workerID    string
	workerJobID string
}

func newParkedWorkerFixture(t *testing.T) *parkedWorkerFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	const at = "2026-11-14T00:00:00Z"
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, parkSession, testdbseed.DefaultProjectID, at, at, at)
	testutil.FailErr(t, "insert worker session", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', ?, 'implementer', 'running', 'p', 'b', ?)`, parkedWorkerJob, testdbseed.DefaultProjectID, parkSession, at)
	testutil.FailErr(t, "insert worker job", err)
	f := &parkedWorkerFixture{
		parkFixture: newParkFixtureOn(t, database), records: workerrecords.New(database),
		coord: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
	}
	f.workerJobID = parkedWorkerJob
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "builder", AgentType: "implementer", ScopeMode: "write", ChildSessionID: parkSession})
	testutil.FailErr(t, "create worker", err)
	f.workerID = w.WorkerID
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.workerID, workerrecords.RoundSpec{JobID: parkedWorkerJob, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return f
}

func TestAnswerDecisionWaitAdviceReactsToAnsweredWorker(t *testing.T) {
	f := newParkedWorkerFixture(t)
	id := f.coord.SessionID
	worker, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "read asking worker", err)

	// Resuming the prior wait would also be valid, but would wake on the wrong worker.
	const workerA = "worker-a"
	_, err = f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-a"}, workerrecords.WorkerSpec{
		Name: workerA, AgentType: "implementer", ScopeMode: "write",
	})
	testutil.FailErr(t, "create prior worker", err)
	store := f.store
	_, err = store.Arm(t.Context(), awaitstore.Lease{
		SessionID: id, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "prior-wait-a", ProfileID: "coordinator",
		Deadline:   time.Now().UTC().Add(time.Hour),
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{workerA}}},
	})
	testutil.FailErr(t, "arm prior wait on worker-a", err)
	testutil.FailErr(t, "interrupt prior wait", store.RetireSession(t.Context(), id, "interrupted", "session interruption"))

	loop := NewLoopEngine()
	deps := busyWaitLoopDeps()
	deps.ParentWorkerReading = func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
		r, err := busyParentReading(ctx, sess)
		if err != nil {
			return r, err
		}
		_ = f.store.DB.QueryRowContext(ctx, `SELECT worker_generation FROM sessions WHERE id = ?`, id).Scan(&r.Generation)
		return r, nil
	}
	loop.SetDeps(deps)
	t.Cleanup(func() { loop.ForgetSession(context.Background(), id) })
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register wait", RegisterWaitTool(registry, loop.Subscriptions, WaitToolDeps{
		Store:          store,
		RuntimeContext: t.Context(),
		WorkerKnown:    WaitWorkerKnown(f.records, fakeWaitJobs{f.workerJobID: id}),
	}))

	args := advisedWaitArgs(t, worker.Name, f.workerJobID)
	_, err = registry.Run(t.Context(), "wait", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: id, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait-after-answer-b", Agent: "coordinator"},
	})
	if reject := toolrejection.AsToolReject(err); reject != nil {
		t.Fatalf("advised wait %v rejected with %s: %v", args, reject.Code, reject.Data)
	}
	testutil.FailErr(t, "run advised wait", err)

	lease, ok, err := store.ForSession(t.Context(), id)
	testutil.FailErr(t, "read installed lease", err)
	if !ok {
		t.Fatal("expected an active lease after advised wait")
	}
	triggers, _ := triggersFromConditions(lease.Conditions)
	finished := workeroutcomes.ParentReading{Known: true, Workers: []workeroutcomes.WorkerReading{
		idleWorkerReading(id, worker.Name, f.workerJobID, "complete"),
		idleWorkerReading(id, workerA, "job-a", "complete"),
	}}
	matches := func(name, job string) bool {
		return waitEventMatches(triggers, waitMatchInput{
			Wake:            anchor.WorkerTaskFinished,
			CompletingJobID: job,
			Worker:          name,
			Conditions:      lease.Conditions,
			WholeSet:        finished.WholeSetWait(""),
			hasGeneration:   true,
		})
	}
	if !matches(worker.Name, f.workerJobID) || matches(workerA, "job-a") {
		t.Fatalf("installed wait %+v must match only the answered worker %q", lease.Conditions, worker.Name)
	}
}

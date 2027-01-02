package wiring

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Shipped manifests supply the transitions and their permitted holds.
func TestEveryAnnouncedPhaseTransitionWakesTheCoordinator(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	// The fixture commits topology phase transitions through the gate below.
	h.Server.Admin.Workflow.Topology.Orchestrator = nil
	limits := &phaseWakeLimits{}
	h.Sessions.Manager.Limits.SetProvider(limits)
	gates := &armedPhaseGates{next: h.Workflows.Manager.Phases.Gates}
	h.Workflows.Manager.Phases.Gates = gates
	all := startableShippedManifests(t)
	for _, m := range all {
		// Seed existing-run scenarios for archived definitions.
		m.Retired = false
		h.RegisterManifest(m)
	}
	ctx := h.OwnerCtx(t, context.Background())
	cases := 0
	for _, key := range sortedKeys(all) {
		m := all[key]
		for _, edge := range announcedPhaseEdges(m) {
			cases++
			t.Run(key+"/"+edge.String(), func(t *testing.T) {
				d := &phaseWakeDriver{h: h, ctx: ctx, limits: limits, gates: gates, catalog: all, manifest: m}
				d.check(t, edge, cases)
			})
		}
	}
	if cases == 0 {
		t.Fatal("no shipped workflow announces a phase transition")
	}
}

// Fixture preparation walks runs with the coordinator loop off, so only the
// transition under test can open a turn.
type phaseWakeLimits struct{ enabled atomic.Bool }

func (l *phaseWakeLimits) SessionLimits(string) settings.SessionLimits {
	limits := settings.DefaultSessionLimits()
	enabled := l.enabled.Load()
	limits.CoordinatorLoop = &enabled
	return limits
}

// armedPhaseGates reports the gates of one run's phase as met while armed.
// Gate conditions have their own contracts; this invariant starts once the
// host commits a transition.
type armedPhaseGates struct {
	next  workflowgates.GateEvaluator
	mu    sync.Mutex
	runID string
	phase string
}

func (g *armedPhaseGates) PhaseGateMet(ctx context.Context, m workflowdef.Manifest, run *wire.WorkflowRun, vars map[string]any) (bool, workflowgates.GateCheckResult, error) {
	g.mu.Lock()
	armed := run != nil && run.ID == g.runID && run.CurrentPhase == g.phase
	g.mu.Unlock()
	if armed {
		return true, workflowgates.GateCheckResult{}, nil
	}
	return g.next.PhaseGateMet(ctx, m, run, vars)
}

func (g *armedPhaseGates) GateLeaves(ctx context.Context, def workflowdef.PhaseDef, run *wire.WorkflowRun, vars map[string]any, names []string) []workflowgates.GateLeaf {
	return g.next.GateLeaves(ctx, def, run, vars, names)
}

func (g *armedPhaseGates) arm(runID, phase string) func() {
	g.mu.Lock()
	g.runID, g.phase = runID, phase
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.runID, g.phase = "", ""
		g.mu.Unlock()
	}
}

type phaseWakeDriver struct {
	h        *Harness
	ctx      context.Context
	limits   *phaseWakeLimits
	gates    *armedPhaseGates
	catalog  map[string]workflowdef.Manifest
	manifest workflowdef.Manifest
	sess     *wire.Session
	dir      string
}

func (d *phaseWakeDriver) check(t *testing.T, edge phaseEdge, n int) {
	d.limits.enabled.Store(false)
	run := d.start(t, n)
	path, ok := pathToPhase(d.manifest, run.CurrentPhase, edge.from)
	if !ok {
		t.Fatalf("no announced path from %q to %q", run.CurrentPhase, edge.from)
	}
	for _, step := range path {
		run = d.move(t, run, step)
	}
	d.prepare(t, run, edge)

	loop := d.h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
	requests := len(d.h.Recording.AllRequests())
	holds := declaredHolds(d.catalog, d.manifest, edge.to)
	if edge.kind != edgeHumanApproval && edge.kind != edgeUserInput {
		session := loop.Outcomes.For(d.sess.ID)
		var last uint64
		for _, wake := range session.Wakes.Snapshot() {
			last = max(last, wake.Sequence)
		}
		d.limits.enabled.Store(true)
		d.move(t, run, edge)
		d.checkHostWake(t, session, last, holds)
		return
	}
	kind := wire.ContinuationActionFeedback
	if edge.kind == edgeHumanApproval {
		kind = wire.ContinuationActionPlanApproval
	}
	ctx, action := actionoutcome.Capture(d.ctx, kind)
	d.ctx = ctx
	d.limits.enabled.Store(true)
	d.move(t, run, edge)
	session := loop.Outcomes.For(d.sess.ID)
	action.Commit(session, d.sess.ID, nil)
	result, err := session.Actions.Await(t.Context(), action.ID())
	testutil.FailErr(t, "await transition", err)
	if result.State == wire.ContinuationStateHeld && holds[string(result.Reason)] {
		return
	}
	if result.State != wire.ContinuationStateContinued {
		t.Fatalf("%s: %+v; wakes: %+v", edge, result, session.Wakes.Snapshot())
	}
	_, err = d.h.Recording.AwaitRequest(t.Context(), requests)
	testutil.FailErr(t, "await transition model request", err)
	d.h.Sessions.Manager.Coordinator.WaitForTurns(d.ctx)
}

func (d *phaseWakeDriver) checkHostWake(t *testing.T, session *actionoutcome.Session, after uint64, holds map[string]bool) {
	t.Helper()
	for _, wake := range session.Wakes.Snapshot() {
		if wake.Sequence <= after {
			continue
		}
		result, err := session.Wakes.Await(t.Context(), strconv.FormatUint(wake.Sequence, 10))
		testutil.FailErr(t, "await host phase wake", err)
		if result.State == wire.WakeStateHeld {
			if holds[string(result.Reason)] {
				return
			}
		}
		if result.State == wire.WakeStateConsumed || result.State == wire.WakeStateDelivered {
			turn, err := session.Turns.Await(t.Context(), result.TurnID)
			testutil.FailErr(t, "await host phase turn", err)
			if !turn.DispatchedAt.IsZero() {
				return
			}
		}
	}
	if holds[holdHostObligation] {
		held, err := d.h.Workflows.Manager.Obligations.HostObligationHeld(d.ctx, d.sess.ID)
		testutil.FailErr(t, "read host obligation", err)
		if held {
			return
		}
	}
	t.Fatalf("phase transition has no dispatched turn or declared hold: %+v", session.Wakes.Snapshot())
}

func (d *phaseWakeDriver) start(t *testing.T, n int) *wire.WorkflowRun {
	t.Helper()
	d.dir = d.h.ProjectDir(t, fmt.Sprintf("phase-wake-%d", n))
	projectID := uuid.NewString()
	d.h.AttachProjectRoot(t, projectID, d.dir)
	sess, err := d.h.Store.Sessions.Create(d.ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureSpec, ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session", err)
	d.sess = sess
	var run *wire.WorkflowRun
	if d.manifest.Attach.Policy == workflowdef.AttachPolicySessionCreate {
		AttachDefaultAmbient(t, d.h, d.ctx, sess.ID)
		run, err = d.h.Workflows.Manager.Store.Runs.ActiveBySession(d.ctx, sess.ID)
		testutil.FailErr(t, "ambient run", err)
		if run != nil {
			testutil.FailErr(t, "seed ambient request", d.h.Store.Transcript.AppendMessages(d.ctx, sess.ID, wire.Message{
				ID: uuid.NewString(), WorkflowRunID: run.ID, Role: wire.MessageRoleUser, Origin: wire.MessageOriginUser, Content: "Change the greeting.",
			}))
		}
	} else {
		run, err = d.h.Workflows.Manager.Starts.StartHuman(d.ctx, sess.ID, wire.StartWorkflowRunRequest{
			WorkflowID: d.manifest.ID, WorkflowVersion: d.manifest.Version, Request: "Change the greeting.",
		})
		testutil.FailErr(t, "start "+d.manifest.ID, err)
	}
	if run == nil || run.WorkflowID != d.manifest.ID {
		t.Fatalf("active run = %+v, want a %s run", run, d.manifest.ID)
	}
	return d.reload(t, run.ID)
}

func (d *phaseWakeDriver) reload(t *testing.T, runID string) *wire.WorkflowRun {
	t.Helper()
	run, err := d.h.Workflows.Manager.Store.Runs.Get(d.ctx, runID)
	testutil.FailErr(t, "get run", err)
	return run
}

// prepare walks an invoked child to its last phase, so completing the child is
// the single step under test.
func (d *phaseWakeDriver) prepare(t *testing.T, run *wire.WorkflowRun, edge phaseEdge) {
	t.Helper()
	if edge.kind != edgeChildComplete {
		return
	}
	child := d.child(t, run)
	manifest, err := d.h.Workflows.Manager.Resolver.ForRun(d.ctx, child)
	testutil.FailErr(t, "child manifest", err)
	for range manifest.PhaseDefs {
		next, ok := manifest.ResolveAdvanceTargetForRun(child, child.CurrentPhase)
		if !ok || terminalPhase(manifest, next) {
			return
		}
		child = d.advance(t, child)
	}
	t.Fatalf("child %s never reached its last phase", child.WorkflowID)
}

func (d *phaseWakeDriver) child(t *testing.T, parent *wire.WorkflowRun) *wire.WorkflowRun {
	t.Helper()
	runs, err := d.h.Workflows.Manager.Store.Runs.ListBySession(d.ctx, d.sess.ID, 100, nil)
	testutil.FailErr(t, "list runs", err)
	for i := range runs {
		if runs[i].ParentRunID != nil && *runs[i].ParentRunID == parent.ID && runs[i].Status == wire.WorkflowRunStatusRunning {
			return &runs[i]
		}
	}
	t.Fatalf("phase %s of %s invoked no running child", parent.CurrentPhase, parent.WorkflowID)
	return nil
}

// move commits one transition through the host path that announces it.
func (d *phaseWakeDriver) move(t *testing.T, run *wire.WorkflowRun, edge phaseEdge) *wire.WorkflowRun {
	t.Helper()
	if run.CurrentPhase != edge.from {
		t.Fatalf("run is at %q, want %q before %s", run.CurrentPhase, edge.from, edge)
	}
	mgr := d.h.Workflows.Manager
	var err error
	switch edge.kind {
	case edgeAutoAdvance:
		return d.advance(t, run)
	case edgeHumanApproval:
		d.approve(t, run)
	case edgeUserInput:
		if edge.choice != "" {
			_, err = mgr.Feedback.ResolveUserDecision(d.ctx, d.sess.ID, run.ID, edge.from, []string{edge.choice}, "")
		} else {
			_, err = mgr.Feedback.ResolveUserFeedback(d.ctx, d.sess.ID, run.ID, edge.from, "Use the defaults.")
		}
	case edgeChildComplete:
		d.advance(t, d.child(t, run))
	case edgeReviewLoop:
		// The verdict's validation has its own contracts; this drives the
		// announcement the host makes once a verdict keeps the loop open.
		mgr.Verdicts.OnReviewLoopHeld(d.ctx, d.sess.ID, edge.decisionRequired)
	case edgeTransition:
		_, err = mgr.Phases.FireTransition(d.ctx, run.ID, edge.transitionID, edge.actor)
	}
	testutil.FailErr(t, edge.String(), err)
	run = d.reload(t, run.ID)
	if run.CurrentPhase != edge.to {
		t.Fatalf("after %s the run is at %q (status %s)", edge, run.CurrentPhase, run.Status)
	}
	return run
}

func (d *phaseWakeDriver) advance(t *testing.T, run *wire.WorkflowRun) *wire.WorkflowRun {
	t.Helper()
	disarm := d.gates.arm(run.ID, run.CurrentPhase)
	defer disarm()
	advanced, err := d.h.Workflows.Manager.Phases.Advance(d.ctx, run.ID)
	testutil.FailErr(t, "advance "+run.WorkflowID+" from "+run.CurrentPhase, err)
	return advanced
}

// approve issues the human approval through the blueprint approval path. The
// approval's readiness conditions have their own contracts, so they read met.
func (d *phaseWakeDriver) approve(t *testing.T, run *wire.WorkflowRun) {
	t.Helper()
	approvals := d.h.Workflows.Manager.Approvals
	def, _ := d.manifest.PhaseByID(run.CurrentPhase)
	ready := conditions.NewRegistry()
	met := func(conditions.EvalContext) (bool, error) { return true, nil }
	for _, name := range []string{"blueprint_materialized", strings.TrimSpace(def.HumanApproval.Readiness)} {
		if name != "" {
			testutil.FailErr(t, "register readiness "+name, ready.Register(name, met))
		}
	}
	original := approvals.Registry
	approvals.Registry = ready
	defer func() { approvals.Registry = original }()
	bp, err := d.h.Workflows.Blueprints.Get(d.ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "get blueprint", err)
	_, err = approvals.ApprovePlan(d.ctx, run.ProjectID, run.BlueprintPath, d.dir, run.ID, run.Revision, workflowdef.HashBlueprintContent(bp.Content))
	testutil.FailErr(t, "approve "+run.CurrentPhase, err)
}

func TestAnsweringUnderHostHoldPreservesWakeOwedAndReplayDoesNotCancelAnswer(t *testing.T) {
	t.Run("park the active turn", func(t *testing.T) {
		checkHostHoldAnswer(t, false)
	})
	t.Run("preceding turn finished before parking", func(t *testing.T) {
		checkHostHoldAnswer(t, true)
	})
}

func checkHostHoldAnswer(t *testing.T, finishBeforePark bool) {
	t.Helper()
	h := BuildForTest(t, WithRecordingLLM())
	h.Sessions.Manager.Limits.SetProvider(&phaseWakeLimits{})
	ctx := h.OwnerCtx(t, t.Context())
	projectDir := h.ProjectDir(t, "host-hold-targeting")
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create session", err)

	// Register a pending host obligation so the initial phase parks on start.
	pendingOb := &stubObligationKind{name: "survey_scan"}
	pendingOb.status.Store(wire.ObligationStatusPending)
	h.Workflows.Manager.Obligations.Register(pendingOb)
	condDeps := conditionstest.Dependencies()
	condDeps.ObligationResolvers = map[string]conditions.ObligationStatusReader{"survey_scan": pendingOb}
	condReg, err := conditions.NewDefaultRegistry(condDeps)
	testutil.FailErr(t, "conditions registry", err)
	h.Workflows.Manager.SetConditionRegistry(condReg)
	h.RegisterManifest(workflowdef.Manifest{
		ID:       "host-hold-start",
		Version:  "1.0.0",
		Name:     "Host Hold Start",
		Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "go"},
		Phases:   []string{"ingest", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "ingest",
				ActivityLabel: "Ingest",
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{workflowdef.ObligationGateLeaf("survey_scan")},
				OnEnter: workflowdef.PhaseOnEnter{
					PromptCoordinator: true,
					Obligations:       []workflowdef.ObligationDef{{Kind: "survey_scan"}},
				},
				Next: "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	// Run releases its cancellation registration before admission unlocks the prompt.
	lifetime := h.Sessions.Manager.Runner.Execution
	beginTurn := func() (context.Context, func()) {
		t.Helper()
		lock := lifetime.Prompt.Acquire(sess.ID)
		if !lock.TryLock() {
			t.Fatal("session still holds the previous prompt")
		}
		turn, err := lifetime.Attach(ctx, sess.ID)
		testutil.FailErr(t, "attach turn", err)
		finish := sync.OnceFunc(func() {
			lifetime.Cancel(sess.ID)
			lock.Unlock()
		})
		t.Cleanup(finish)
		return turn, finish
	}
	first, finishFirst := beginTurn()
	var answer context.Context
	var finishAnswer func()
	pendingOb.onEnterHook = func() {
		if first.Err() != nil {
			t.Fatalf("turn ended before phase entry: %v", context.Cause(first))
		}
		if !finishBeforePark {
			if other := lifetime.Prompt.Acquire(sess.ID); other.TryLock() {
				other.Unlock()
				t.Fatal("two prompts acquired the same session")
			}
			return
		}
		finishFirst()
		if lifetime.Running(sess.ID) {
			t.Fatal("the finished turn retained its cancellation registration")
		}
		answer, finishAnswer = beginTurn()
	}

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "host-hold-start", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	if got := pendingOb.onEnterCalls.Load(); got != 1 {
		t.Fatalf("entered obligation %d times, want once", got)
	}
	if !finishBeforePark {
		if !errors.Is(context.Cause(first), lifecycle.ErrHostContinuation) {
			t.Fatalf("preceding turn cause = %v, want ErrHostContinuation", context.Cause(first))
		}
		finishFirst()
		answer, finishAnswer = beginTurn()
	}
	if answer == nil {
		t.Fatal("the answer did not start during phase entry")
	}
	if answer.Err() != nil {
		t.Fatalf("parking canceled the answer: %v", context.Cause(answer))
	}
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "ReconcileRun during host hold", err)
	if answer.Err() != nil {
		t.Fatalf("reconciling the parked phase canceled the answer: %v", context.Cause(answer))
	}

	obs := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Observations
	obs.ObservePrompt(ctx, sess.ID)(inject.CoordinatorTurnFrame{
		WorkflowRevision:   run.Revision,
		WorkflowEntryID:    1,
		AnsweringUnderHost: true,
		RunContext:         wire.CoordinatorRunContext{RunID: run.ID, CurrentPhase: "ingest"},
	})
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read vars after AnsweringUnderHost", err)
	if wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run); !ok || !wake.WakeOwed {
		t.Fatalf("WakeOwed cleared by AnsweringUnderHost: (%+v, %v)", wake, ok)
	}
	finishAnswer()
	obs.ObservePrompt(ctx, sess.ID)(inject.CoordinatorTurnFrame{
		WorkflowRevision:   run.Revision,
		WorkflowEntryID:    1,
		AnsweringUnderHost: false,
		RunContext:         wire.CoordinatorRunContext{RunID: run.ID, CurrentPhase: "ingest"},
	})
	vars, err = h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read vars after matching observation", err)
	if wake, ok := runstate.CommittedPhaseWakeFromVars(vars, run); !ok || wake.WakeOwed {
		t.Fatalf("WakeOwed not cleared by matching observation: (%+v, %v)", wake, ok)
	}
}

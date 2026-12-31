package workflow

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// policyRuns answers with a stored workflow and fails the reads it is told to.
type policyRuns struct {
	runstate.RunsRepository
	manifest                     string
	runErr, manifestErr, varsErr error
	phase                        string
}

func (r *policyRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if r.runErr != nil {
		return nil, r.runErr
	}
	run, err := r.RunsRepository.ActiveBySession(ctx, sessionID)
	if run != nil && r.phase != "" {
		run.CurrentPhase = r.phase
	}
	return run, err
}

func (r *policyRuns) Get(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	run, err := r.RunsRepository.Get(ctx, runID)
	if run != nil && r.phase != "" {
		run.CurrentPhase = r.phase
	}
	return run, err
}

func (r *policyRuns) ActiveStateBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, map[string]any, error) {
	run, err := r.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return nil, nil, err
	}
	vars, err := r.GetScaffoldVars(ctx, run.ID)
	return run, vars, err
}

func (r *policyRuns) RunManifest(context.Context, string) (string, error) {
	return r.manifest, r.manifestErr
}

func (r *policyRuns) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if r.varsErr != nil {
		return nil, r.varsErr
	}
	return r.RunsRepository.GetScaffoldVars(ctx, runID)
}

// Every answer about the active phase is the workflow's own or an error. An
// unread workflow is never answered as a session without one.
func TestWorkflowPolicyIsKnownOrAnError(t *testing.T) {
	type reads struct{ manifest, vars, phase bool }
	ctx := t.Context()
	mgr, _, _, _ := testManager(t)
	policy, ambient := mgr.Policy, mgr.Ambient
	readers := map[string]struct {
		read     func(sessionID string) (any, error)
		declared any
		absent   any
		uses     reads
	}{
		"allowed agents": {func(id string) (any, error) { return policy.AllowedAgents(ctx, id) },
			[]string{"code-reviewer"}, spawn.AmbientAllowedAgents(), reads{manifest: true}},
		"agent tool access": {func(id string) (any, error) { return policy.AgentToolAccess(ctx, id, "code-reviewer") },
			sandbox.ToolAccessAll, sandbox.ToolAccessProfile, reads{manifest: true}},
		"current phase": {func(id string) (any, error) { return policy.CurrentPhase(ctx, id) },
			"ingest", "", reads{}},
		"review loop": {func(id string) (any, error) { return policy.ActivePhaseHasReviewLoop(ctx, id) },
			true, false, reads{manifest: true, phase: true}},
		"review verdict": {func(id string) (any, error) { return policy.ActiveReviewVerdictPending(ctx, id) },
			true, false, reads{manifest: true, phase: true, vars: true}},
		"required evidence": {func(id string) (any, error) { return policy.ActivePhaseRequiresEvidence(ctx, id, "review") },
			true, false, reads{manifest: true, phase: true}},
		"report phase": {func(id string) (any, error) { return policy.ReportPhase(ctx, id) },
			workflowfacts.ReportPhase{Phase: "ingest", Declared: true, Ahead: true}, workflowfacts.ReportPhase{}, reads{manifest: true, phase: true}},
		"obligations": {func(id string) (any, error) { return policy.PendingObligations(ctx, id) },
			workflowfacts.PendingObligations{Phase: "ingest", Kinds: []string{"scan"}}, workflowfacts.PendingObligations{}, reads{manifest: true, phase: true, vars: true}},
		"coordinator profile and rules": {func(id string) (any, error) { return policy.ActiveManifest(ctx, id) },
			workflowfacts.ActiveWorkflowManifest{CoordinatorProfile: "reviewer", Rules: []string{"evidence"}, HostPhaseAdvance: true},
			workflowfacts.ActiveWorkflowManifest{}, reads{manifest: true, phase: true}},
		"worker limits": {func(id string) (any, error) { return ambient.ParallelTaskLimits(ctx, id) },
			workflowfacts.ParallelTaskLimits{Total: 3, Read: 2, Write: 1}, workflowfacts.ParallelTaskLimits{}, reads{manifest: true, phase: true}},
		"policy of the turn": {func(id string) (any, error) {
			snapshot, err := policy.PolicySnapshot(ctx, id)
			return snapshot.ReviewLoopActive, err
		}, true, false, reads{manifest: true, vars: true, phase: true}},
		"closeout gates": {func(id string) (any, error) {
			state, err := policy.ActiveCloseoutGateState(ctx, id)
			return state.Gated, err
		}, true, false, reads{manifest: true, vars: true, phase: true}},
		"host hold": {func(id string) (any, error) { return mgr.Obligations.HostObligationHeld(ctx, id) },
			true, false, reads{manifest: true, vars: true, phase: true}},
		"touch paths": {func(id string) (any, error) { return ambient.PhaseTouchPaths(ctx, id) },
			[]string{"src/**"}, []string(nil), reads{manifest: true, phase: true}},
	}

	plain := obligationTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": plain})
	wireTestObligation(t, mgr, &stubWorkflowObligation{status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusPending}})
	_, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)

	declared := plain
	declared.AllowedAgents = []string{"code-reviewer"}
	declared.AgentToolAccess = map[string]sandbox.ToolAccess{"code-reviewer": sandbox.ToolAccessAll}
	declared.CoordinatorProfile = "reviewer"
	declared.Rules = []string{"evidence"}
	phase := plain.PhaseDefs[0]
	phase.Gates = append([]string{"evidence_passed:review"}, phase.Gates...)
	phase.ReviewLoop = &workflowdef.ReviewLoopDef{EvidenceKey: "review"}
	phase.ParallelTask = &workflowdef.ParallelTask{MaxWorkers: 3, MaxReadWorkers: 2, MaxWriteWorkers: 1}
	phase.TouchPaths = []string{"src/**"}
	report := plain.PhaseDefs[1]
	report.Gates = []string{"topology_report_delivered"}
	declared.PhaseDefs = []workflowdef.PhaseDef{phase, report}
	stored, err := workflowdef.EncodeRunManifest(declared)
	testutil.FailErr(t, "store workflow", err)
	runs := &policyRuns{RunsRepository: mgr.Store.Runs, manifest: stored}
	policy.Runs, ambient.Runs, mgr.Obligations.Runs, mgr.Resolver.Runs = runs, runs, runs, runs
	mgr.Phases.Runs = runs

	unread := errors.New("store cannot be read")
	for name, reader := range readers {
		t.Run(name, func(t *testing.T) {
			*runs = policyRuns{RunsRepository: mgr.Store.Runs, manifest: stored}
			answers := func(sessionID string, want any) {
				t.Helper()
				if got, err := reader.read(sessionID); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%q: got %#v, %v; want %#v", sessionID, got, err, want)
				}
			}
			fails := func(read string, slot *error) {
				t.Helper()
				*slot = unread
				defer func() { *slot = nil }()
				var held *noticeerr.UnreadError
				if got, err := reader.read("sess-1"); !errors.Is(err, unread) || !errors.As(err, &held) {
					t.Fatalf("unread %s: got %#v, %v", read, got, err)
				}
			}
			answers("sess-1", reader.declared)
			answers("another", reader.absent)
			fails("run", &runs.runErr)
			if reader.uses.manifest {
				fails("workflow", &runs.manifestErr)
			}
			if reader.uses.phase {
				runs.phase = "gone"
				if got, err := reader.read("sess-1"); !knownMissingPhase(err) {
					t.Fatalf("phase the workflow does not have: got %#v, %v", got, err)
				}
				runs.phase = ""
			}
			if reader.uses.vars {
				fails("variables", &runs.varsErr)
			}
			answers("sess-1", reader.declared)
		})
	}
}

// knownMissingPhase reports the settled fact that a run is in a phase its
// workflow does not have. No later read changes it, so it is no failed read.
func knownMissingPhase(err error) bool {
	var missing *workflowdef.PhaseMissingError
	var unread *noticeerr.UnreadError
	return errors.As(err, &missing) && !errors.As(err, &unread) && runstate.RunCannotContinue(err)
}

// A run in a phase its workflow does not have meets no gate, awaits no known
// approval and gives no work out. It stays where it is.
func TestARunOutsideItsWorkflowDoesNotGoOn(t *testing.T) {
	ctx := t.Context()
	mgr, sessions, _, _ := testManager(t)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": obligationTestManifest()})
	wireTestObligation(t, mgr, &stubWorkflowObligation{status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusPending}})
	started, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)

	run, err := mgr.Store.Runs.Get(ctx, started.ID)
	testutil.FailErr(t, "read run", err)
	manifest, err := mgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "read workflow", err)
	run.CurrentPhase = "gone"
	_, err = sessions.DB().ExecContext(ctx, `UPDATE workflow_runs SET current_phase = 'gone' WHERE id = ?`, run.ID)
	testutil.FailErr(t, "put the run into another phase", err)

	for name, act := range map[string]func() error{
		"gates without predicates": func() error {
			_, _, err := workflowgates.FailClosedGateEvaluator{}.PhaseGateMet(ctx, manifest, run, nil)
			return err
		},
		"advance": func() error { _, err := mgr.Phases.TryAutoAdvance(ctx, run.ID); return err },
		"approve": func() error {
			_, err := mgr.Approvals.SyncHumanApproval(ctx, run.ID, "", "expected-digest")
			return err
		},
		"awaits approval": func() error {
			approval := *run
			approval.BlueprintPath = "plan.md"
			vars := map[string]any{"human_approval": map[string]any{"active": true}}
			_, err := mgr.Approvals.AwaitsHumanApproval(ctx, &approval, vars)
			return err
		},
		"planned work": func() error { _, _, err := mgr.Fanout.WorkflowWork(ctx, "sess-1", "leg-1"); return err },
		"worker task": func() error {
			return mgr.Fanout.AssertWorkerTask(ctx, &api.WorkerTask{WorkflowRunID: run.ID, WorkflowPhase: run.CurrentPhase})
		},
		"display":         func() error { _, err := mgr.Presentation.ComputeRunUI(ctx, run); return err },
		"open a turn":     func() error { return mgr.Policy.AssertSessionRunnable(ctx, "sess-1") },
		"settled work":    func() error { return mgr.Obligations.RecordObligationTerminal(ctx, run.ID, "scan") },
		"stored report":   func() error { _, err := mgr.Reports.RecoverReportDelivery(ctx, run); return err },
		"entered phases":  func() error { _, err := mgr.Phases.ActivateInitial(ctx, run, manifest, "", false, nil); return err },
		"board read":      func() error { return mgr.Fanout.RecordBoardOrientReady(ctx, "sess-1", "board") },
		"finished worker": func() error { return mgr.Fanout.RecordWorkerTerminalProof(ctx, "sess-1", "job-1", "ok") },
	} {
		if err := act(); !knownMissingPhase(err) {
			t.Errorf("%s: a run outside its workflow was answered: %v", name, err)
		}
	}
	after, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "read run", err)
	if after.CurrentPhase != "gone" || after.Status != started.Status {
		t.Fatalf("run = %s in %s", after.Status, after.CurrentPhase)
	}
}

type unreadableSessions struct {
	SessionLookup
	err error
}

func (s *unreadableSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.SessionLookup.Get(ctx, id)
}

// A plan is ready to implement by its run and session as they are. One that
// cannot be read is an error, never readiness.
func TestPlanReadinessNeedsReadFacts(t *testing.T) {
	ctx := t.Context()
	mgr, _, _, _ := testManager(t)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": obligationTestManifest()})
	wireTestObligation(t, mgr, &stubWorkflowObligation{status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusPending}})
	_, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)

	sessions := &unreadableSessions{SessionLookup: mgr.Policy.Sessions}
	runs := &policyRuns{RunsRepository: mgr.Store.Runs}
	ready := RegistryWorkflowReadyChecker{Registry: conditions.NewRegistry(), Sessions: sessions, Runs: runs}
	unread := errors.New("store cannot be read")
	for read, slot := range map[string]*error{"session": &sessions.err, "run": &runs.runErr, "variables": &runs.varsErr} {
		*slot = unread
		if met, err := ready.ImplementWorkflowReady(ctx, "sess-1", "plan.md"); met || !errors.Is(err, unread) {
			t.Errorf("unread %s: ready = %v, %v", read, met, err)
		}
		*slot = nil
		if _, err := ready.ImplementWorkflowReady(ctx, "sess-1", "plan.md"); err != nil {
			t.Errorf("after the %s can be read: %v", read, err)
		}
	}
}

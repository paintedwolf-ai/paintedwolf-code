package workflow

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkflowObligation struct {
	status   api.WorkflowRunObligation
	enterErr error
	readErr  error
	onEnter  func(*api.WorkflowRun)
}

func (s *stubWorkflowObligation) Kind() string { return "scan" }

func (s *stubWorkflowObligation) ValidateParams(map[string]any) error { return nil }

func (s *stubWorkflowObligation) OnPhaseEnter(_ context.Context, run *api.WorkflowRun, _ int64, _ string, _ map[string]any) error {
	if s.onEnter != nil {
		s.onEnter(run)
	}
	return s.enterErr
}

func (s *stubWorkflowObligation) Status(context.Context, string, string) (api.WorkflowRunObligation, error) {
	return s.status, s.readErr
}

func obligationTestManifest() workflowdef.Manifest {
	return workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "obligationtest",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "ingest",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{workflowdef.ObligationGateLeaf("scan")},
				OnEnter: workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{
					Kind: "scan", Params: map[string]any{"categories": []any{"security"}},
				}}},
				Next: "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
}

func wireTestObligation(t *testing.T, mgr *RunManager, obligation ObligationKind) {
	t.Helper()
	mgr.Obligations.Register(obligation)
	deps := conditionstest.Dependencies()
	deps.ObligationResolvers = map[string]conditions.ObligationStatusReader{"scan": obligation}
	reg, err := conditions.NewDefaultRegistry(deps)
	testutil.FailErr(t, "conditions registry", err)
	mgr.SetConditionRegistry(reg)
}

func TestRecordObligationTerminalAdvancesPhase(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	obligation := &stubWorkflowObligation{status: api.WorkflowRunObligation{
		Kind: "scan", Status: api.ObligationStatusPending,
	}}
	wireTestObligation(t, mgr, obligation)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": obligationTestManifest()})

	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)
	pending, err := mgr.Policy.PendingObligations(ctx, "sess-1")
	testutil.FailErr(t, "read pending obligations", err)
	if len(pending.Kinds) != 1 || pending.Kinds[0] != "scan" {
		t.Fatalf("pending obligations = %#v", pending)
	}

	obligation.readErr = errors.New("scan ledger cannot be read")
	if pending, err := mgr.Policy.PendingObligations(ctx, "sess-1"); !errors.Is(err, obligation.readErr) || len(pending.Kinds) != 0 {
		t.Fatalf("unread obligations = %#v, %v", pending, err)
	}
	obligation.readErr = nil

	obligation.status = api.WorkflowRunObligation{
		Kind: "scan", Status: api.ObligationStatusComplete, Detail: map[string]any{"findings_count": 4},
	}
	testutil.FailErr(t, "record terminal obligation", mgr.Obligations.RecordObligationTerminal(ctx, run.ID, "scan"))

	after, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run", err)
	if after.CurrentPhase != "done" {
		t.Fatalf("phase = %q, want done", after.CurrentPhase)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars", err)
	scanSummary, _ := ObligationsFromVars(vars)["scan"].(map[string]any)
	// Scaffold vars round-trip through JSON, so numbers come back as float64.
	if scanSummary["status"] != api.ObligationStatusComplete || fmt.Sprintf("%v", scanSummary["findings_count"]) != "4" {
		t.Fatalf("scan obligation = %#v", scanSummary)
	}
}

func TestObligationEnqueueFailureSettlesPhase(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	obligation := &stubWorkflowObligation{
		status:   api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusEmpty},
		enterErr: errors.New("snapshot unavailable"),
	}
	wireTestObligation(t, mgr, obligation)
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": obligationTestManifest()})

	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars", err)
	scanSummary, _ := ObligationsFromVars(vars)["scan"].(map[string]any)
	if scanSummary["status"] != api.ObligationStatusFailed || scanSummary["error"] != "snapshot unavailable" {
		t.Fatalf("scan obligation = %#v", scanSummary)
	}
}

func TestAdvanceConvergesAcrossSettledObligation(t *testing.T) {
	mgr, _, _, projectDir := testManager(t)
	obligation := &stubWorkflowObligation{status: api.WorkflowRunObligation{
		Kind: "scan", Status: api.ObligationStatusPending,
	}}
	obligation.onEnter = func(*api.WorkflowRun) {
		obligation.status.Status = api.ObligationStatusComplete
	}
	wireTestObligation(t, mgr, obligation)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "convergeobligation",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "plan",
				CompleteWhen:       vocabulary.CompleteWhenGatesSatisfied,
				Gates:              []string{"fanout_planned"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
				Next:               "ingest",
			},
			{
				ID:           "ingest",
				CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates:        []string{workflowdef.ObligationGateLeaf("scan")},
				OnEnter: workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{
					Kind: "scan", Params: map[string]any{"categories": []any{"security"}},
				}}},
				Next: "execute",
			},
			{
				ID: "execute", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
				Gates: []string{"worker_cycle_ready"}, Next: "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"convergeobligation@1.0.0": manifest})

	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "convergeobligation", "1.0.0")
	testutil.FailErr(t, "start run", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars", err)
	vars = runstate.SatisfyGateInVars(vars, "fanout_planned")
	testutil.FailErr(t, "update vars", mgr.Store.State.UpdateVars(ctx, run, projectDir, vars))

	advanced, err := mgr.Phases.Advance(ctx, run.ID)
	testutil.FailErr(t, "advance", err)
	if advanced.CurrentPhase != "execute" {
		t.Fatalf("phase = %q, want execute", advanced.CurrentPhase)
	}
}

func TestObligationEntryScopingAndReconciliationRecovery(t *testing.T) {
	mgr, _, _, projectDir := testManager(t)
	var enterCalls int
	obligation := &stubWorkflowObligation{
		status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusEmpty},
		onEnter: func(*api.WorkflowRun) {
			enterCalls++
		},
	}
	wireTestObligation(t, mgr, obligation)
	manifest := obligationTestManifest()
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": manifest})

	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "obligationtest", "1.0.0")
	testutil.FailErr(t, "start run", err)
	if enterCalls != 1 {
		t.Fatalf("initial enterCalls = %d, want 1", enterCalls)
	}

	// Once the obligation is non-empty, reconciliation does not call OnPhaseEnter again.
	obligation.status.Status = api.ObligationStatusPending
	_, err = mgr.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "reconcile with pending obligation", err)
	if enterCalls != 1 {
		t.Fatalf("reconcile with pending obligation called OnPhaseEnter again (%d)", enterCalls)
	}

	// If the ledger is still empty (e.g., process crashed before enqueue), reconciliation starts it.
	obligation.status.Status = api.ObligationStatusEmpty
	_, err = mgr.Children.ReconcileRun(ctx, run.ID)
	testutil.FailErr(t, "reconcile with empty obligation", err)
	if enterCalls != 2 {
		t.Fatalf("reconcile with empty obligation enterCalls = %d, want 2", enterCalls)
	}

	// An enqueue failure stamped for entry 1 applies to entry 1 but NOT to a newer entry 2.
	def, ok := manifest.PhaseByID(run.CurrentPhase)
	if !ok {
		t.Fatalf("missing phase %q in manifest", run.CurrentPhase)
	}
	obligation.enterErr = errors.New("enqueue unavailable")
	testutil.FailErr(t, "trigger failed enqueue", mgr.Obligations.TriggerOnEnter(ctx, run, 1, projectDir, def))
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "get vars after enqueue failure", err)
	if !conditions.ObligationFailedInVars(vars, "scan") {
		t.Fatal("expected ObligationFailedInVars = true for matching entry 1")
	}
	entry2Vars := runstate.StampPhaseWake(vars, runstate.PhaseWakeRecord{
		EntryID: 2, Kind: runstate.PhaseWakeReenter, Phase: run.CurrentPhase, PreviousPhase: run.CurrentPhase, WakeOwed: true,
	})
	if conditions.ObligationFailedInVars(entry2Vars, "scan") {
		t.Fatal("entry 1 enqueue failure unexpectedly matched entry 2")
	}
}

type entryScopedObligationStub struct {
	entryIDFn func(ctx context.Context, runID, phase string) (int64, bool, error)
	byEntry   map[int64]string
	entered   []int64
}

func (s *entryScopedObligationStub) Kind() string                          { return "scan" }
func (s *entryScopedObligationStub) ValidateParams(_ map[string]any) error { return nil }
func (s *entryScopedObligationStub) OnPhaseEnter(_ context.Context, _ *api.WorkflowRun, entryID int64, _ string, _ map[string]any) error {
	s.entered = append(s.entered, entryID)
	s.byEntry[entryID] = api.ObligationStatusPending
	return nil
}
func (s *entryScopedObligationStub) Status(ctx context.Context, runID, phase string) (api.WorkflowRunObligation, error) {
	entryID, _, err := s.entryIDFn(ctx, runID, phase)
	if err != nil {
		return api.WorkflowRunObligation{}, err
	}
	st := s.byEntry[entryID]
	if st == "" {
		st = api.ObligationStatusEmpty
	}
	return api.WorkflowRunObligation{Kind: "scan", Status: st}, nil
}

func TestPauseResumeKeepsExistingCompletedScanWhileReentryStartsFresh(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	stub := &entryScopedObligationStub{
		entryIDFn: mgr.Obligations.EntryID,
		byEntry:   map[int64]string{},
	}
	wireTestObligation(t, mgr, stub)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:       "resume-reentry-scan",
		Version:  "1.0.0",
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:                 "scan",
				CompleteWhen:       vocabulary.CompleteWhenGatesSatisfied,
				Gates:              []string{workflowdef.ObligationGateLeaf("scan"), "ready"},
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
				OnEnter: workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{
					Kind: "scan", Params: map[string]any{"categories": []any{"security"}, "full": true},
				}}},
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "reenter_scan", To: "scan", Actors: []string{workflowdef.TransitionActorHuman}},
				},
				Next: "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"resume-reentry-scan@1.0.0": manifest})

	ctx := context.Background()
	run, err := startRun(ctx, mgr, "sess-1", "resume-reentry-scan", "1.0.0")
	testutil.FailErr(t, "start run", err)
	if len(stub.entered) != 1 || stub.entered[0] != 1 {
		t.Fatalf("initial entered = %v, want [1]", stub.entered)
	}
	// Mark entry 1's scan complete.
	stub.byEntry[1] = api.ObligationStatusComplete

	// Pause and Resume: Resume bumps wake EntryID for delivery, but keeps
	// ObligationEntryID = 1 so no second scan is started.
	_, err = mgr.Controls.Pause(ctx, run.ID, "paused by user")
	testutil.FailErr(t, "pause run", err)
	resumed, err := mgr.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume run", err)
	if len(stub.entered) != 1 {
		t.Fatalf("pause/resume started a second scan: entered = %v, want [1]", stub.entered)
	}
	obEntry, legacy, err := mgr.Obligations.EntryID(ctx, resumed.ID, "scan")
	testutil.FailErr(t, "EntryID after resume", err)
	if legacy || obEntry != 1 {
		t.Fatalf("Obligations.EntryID after resume = (%d, legacy=%v), want (1, false)", obEntry, legacy)
	}
	status, err := stub.Status(ctx, resumed.ID, "scan")
	testutil.FailErr(t, "Status after resume", err)
	if status.Status != api.ObligationStatusComplete {
		t.Fatalf("status after resume = %+v, want complete", status)
	}

	// Control: a real same-phase reentry starts fresh scan work under the new entry ID.
	reentered, err := mgr.Phases.FireTransition(ctx, resumed.ID, "reenter_scan", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "reenter scan phase", err)
	reentryObID, legacy, err := mgr.Obligations.EntryID(ctx, reentered.ID, "scan")
	testutil.FailErr(t, "EntryID after reentry", err)
	if legacy || reentryObID <= 1 {
		t.Fatalf("Obligations.EntryID after reentry = (%d, legacy=%v), want >1", reentryObID, legacy)
	}
	if len(stub.entered) != 2 || stub.entered[1] != reentryObID {
		t.Fatalf("reentry entered = %v, want [1, %d]", stub.entered, reentryObID)
	}
}

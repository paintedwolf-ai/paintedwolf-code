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
	return s.status, nil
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

func wireTestObligation(t *testing.T, mgr *RunManager, obligation *stubWorkflowObligation) {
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

package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type unreadableChats struct {
	runstate.Sessions
	err error
}

func (c unreadableChats) Get(context.Context, string) (*api.Session, error) { return nil, c.err }

func (c unreadableChats) ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error) {
	return store.RootAuthority{}, c.err
}

// A chat that could not be read neither decides a step of its run nor changes
// what is stored about it.
func TestUnreadableChatStopsEveryWorkflowDecision(t *testing.T) {
	failed := errors.New("read failed")
	chats := unreadableChats{err: failed}
	approval := workflowdef.PhaseDef{ID: "review", HumanApproval: &workflowdef.HumanApprovalConfig{}}
	for name, decide := range map[string]func(context.Context, *RunManager, *conditions.ConditionRegistry, *api.WorkflowRun) error{
		"phase gate": func(ctx context.Context, _ *RunManager, reg *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			manifest := workflowdef.Manifest{PhaseDefs: []workflowdef.PhaseDef{{ID: run.CurrentPhase, CompleteWhen: "topology_stage_complete", BindTopologyStage: "implement"}}}
			_, _, err := RegistryGateEvaluator{Registry: reg, Sessions: chats}.PhaseGateMet(ctx, manifest, run, nil)
			return err
		},
		"plan readiness": func(ctx context.Context, mgr *RunManager, reg *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			_, err := RegistryWorkflowReadyChecker{Registry: reg, Sessions: chats, Runs: mgr.Store.Runs}.ImplementWorkflowReady(ctx, run.SessionID, run.BlueprintPath)
			return err
		},
		"offered choice": func(ctx context.Context, mgr *RunManager, _ *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			mgr.Phases.Sessions = chats
			_, err := mgr.Phases.ChoiceTransitionArmed(ctx, run, workflowdef.Manifest{}, workflowdef.PhaseTransitionDef{When: "topology_stage_complete"}, nil)
			return err
		},
		"phase entry": func(ctx context.Context, _ *RunManager, reg *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			_, err := workflowphases.ApplyPhaseOnEnter(ctx, workflowphases.PhaseEnterRequest{
				Sessions: chats, SessionID: run.SessionID, Manifest: workflowdef.Manifest{PhaseDefs: []workflowdef.PhaseDef{approval}},
				PhaseID: approval.ID, BlueprintPath: run.BlueprintPath, Registry: reg,
			})
			return err
		},
		"automatic approval": func(ctx context.Context, mgr *RunManager, _ *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			mgr.Approvals.Sessions = chats
			_, err := mgr.Approvals.AutoApproveOnPhase(ctx, run, workflowdef.Manifest{}, approval, runstate.ApplyMergedParams(nil, map[string]string{"auto_approve": "true"}))
			return err
		},
		"stored state": func(ctx context.Context, mgr *RunManager, _ *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			_, err := runstate.NewVariables(mgr.Store.Runs, mgr.Store.State, chats).Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
				return vars, true, nil
			})
			return err
		},
		"stored command": func(ctx context.Context, mgr *RunManager, _ *conditions.ConditionRegistry, run *api.WorkflowRun) error {
			resolver := mgr.Resolver
			resolver.Sessions = chats
			return (&runstate.Journal{Commands: mgr.Store.Commands, Vars: mgr.Store.Runs, Directories: resolver}).
				Commit(ctx, run, "advance", nil, nil, nil, "", runstate.WorkerMutation{}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, _, plans, _ := testManager(t)
			reg, err := conditions.NewDefaultRegistry(registryDepsForTests(mgr, plans, conditionstest.Dependencies()))
			testutil.FailErr(t, "condition registry", err)
			mgr.SetConditionRegistry(reg)
			run, err := startRun(t.Context(), mgr, "sess-1", "plan", "1.0.1")
			testutil.FailErr(t, "start run", err)
			before, err := mgr.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read run", err)

			if err := decide(t.Context(), mgr, reg, run); !errors.Is(err, failed) {
				t.Fatalf("decided without the chat: err = %v", err)
			}
			after, err := mgr.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read run again", err)
			if after.Revision != before.Revision || after.CurrentPhase != before.CurrentPhase {
				t.Fatalf("run changed from %+v to %+v", before, after)
			}
		})
	}
}

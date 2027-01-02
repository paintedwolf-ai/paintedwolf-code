package workflow

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	toolguard "github.com/lycaon/lycaon/internal/workflow/toolguard"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkflowWork resolves planned survey legs and registered review questions.
func (m *Fanout) WorkflowWork(ctx context.Context, sessionID, workID string) (spawn.WorkflowWork, bool, error) {
	workID = strings.TrimSpace(workID)
	if workID == "" {
		return spawn.WorkflowWork{}, false, nil
	}
	run, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil {
		return spawn.WorkflowWork{}, false, err
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return spawn.WorkflowWork{}, false, err
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return spawn.WorkflowWork{}, false, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return spawn.WorkflowWork{}, false, err
	}
	if def.ReviewLoop != nil {
		if work, known := m.Assignments.Work(run, *def.ReviewLoop, workID); known {
			return work, true, nil
		}
	}
	plan, planned := runstate.FanoutPlanForPhase(vars, def)
	if !planned {
		if def.ReviewLoop == nil || def.ReviewLoop.FollowupAttempts == 0 {
			return spawn.WorkflowWork{}, false, nil
		}
		known, err := m.Questions.WorkKnown(vars, def.ID, workID)
		if err != nil {
			return spawn.WorkflowWork{}, false, err
		}
		if known {
			return spawn.WorkflowWork{RunID: run.ID, Phase: run.CurrentPhase, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, true, nil
		}
		return spawn.WorkflowWork{}, false, nil
	}
	for _, leg := range plan.Legs {
		if leg.ID == workID {
			work := spawn.WorkflowWork{RunID: run.ID, Phase: run.CurrentPhase, AgentType: leg.AgentType, Scope: leg.Scope}
			if len(leg.DoneWhen) > 0 {
				work.Charter = &api.WorkerTaskCharter{Goal: leg.Prompt, DoneWhen: leg.DoneWhen, SharedContext: plan.ThreatModel}
			}
			return work, true, nil
		}
	}
	return spawn.WorkflowWork{}, false, nil
}

// BindWorkflowTask stamps provenance on a task and works out what a review task
// reviews. It records nothing.
func (m *Fanout) BindWorkflowTask(ctx context.Context, tctx tools.ToolContext, workID string, task *api.WorkerTask) (*reviewcoverage.Reservation, error) {
	run, err := m.Runs.ActiveBySession(ctx, tctx.Identity.SessionID)
	if err != nil {
		return nil, err
	}
	if tctx.Source.AskMode && runstate.IsAmbientRun(run) {
		run = nil
	}
	if run == nil {
		if workID != "" {
			if m.PlannedWorkKnown != nil {
				known, kErr := m.PlannedWorkKnown(ctx, tctx.Identity.SessionID, strings.TrimSpace(workID))
				if kErr != nil || known {
					task.WorkflowWorkID = strings.TrimSpace(workID)
					return nil, kErr
				}
			}
			return nil, toolguard.RejectFanoutTask("no_active_workflow", task)
		}
		return nil, nil
	}
	task.WorkflowRunID, task.WorkflowPhase, task.WorkflowWorkID = run.ID, run.CurrentPhase, strings.TrimSpace(workID)
	if err := m.AssertWorkerTask(ctx, task); err != nil {
		return nil, err
	}
	return m.Assignments.Bind(ctx, run, task)
}

// ReviewsInLoop reports whether the task's agent is a reviewer in a review
// phase. A loop can leave its reviewers unnamed, so what the agent can do counts
// too.
func (m *Fanout) ReviewsInLoop(ctx context.Context, task api.WorkerTask) (bool, error) {
	if task.WorkflowRunID == "" {
		return false, nil
	}
	manifest, err := m.Resolver.ForRunID(ctx, task.WorkflowRunID)
	if err != nil {
		return false, err
	}
	phase, ok := manifest.PhaseByID(task.WorkflowPhase)
	if !ok || phase.ReviewLoop == nil {
		return false, nil
	}
	loop := phase.ReviewLoop
	return agentdef.DeclaresAny(task.AgentType, agentdef.CapabilityReview, agentdef.CapabilityPlanReview, agentdef.CapabilitySecurity) ||
		slices.Contains(runstate.DedupeReviewAgents(loop.RequiredAgents, loop.IfSpawnable, loop.CoverageReviewers), task.AgentType), nil
}

// RecordReviewTx records a task's review binding in the transaction that adds
// its job.
func (m *Fanout) RecordReviewTx(ctx context.Context, tx *sql.Tx, reservation reviewcoverage.Reservation) error {
	return m.Assignments.Records.RecordReviewBindingTx(ctx, tx, reservation)
}

// AssertWorkerTask is called again under queue admission to serialize attempts.
func (m *Fanout) AssertWorkerTask(ctx context.Context, task *api.WorkerTask) error {
	run, err := m.Runs.Get(ctx, task.WorkflowRunID)
	if err != nil {
		return err
	}
	if run == nil || run.CurrentPhase != task.WorkflowPhase {
		return toolguard.RejectFanoutTask("workflow_phase_changed", task)
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return err
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return err
	}
	plan, planned := runstate.FanoutPlanForPhase(vars, def)
	if !planned {
		if def.ReviewLoop != nil {
			if handled, err := m.Assignments.AssertDeclared(ctx, run, *def.ReviewLoop, task); handled {
				return err
			}
		}
		if def.ReviewLoop != nil && def.ReviewLoop.FollowupAttempts > 0 && task.WorkflowWorkID != "" {
			return m.Questions.AssertTask(ctx, run, *def.ReviewLoop, vars, task)
		}
		if task.WorkflowWorkID != "" {
			if strings.TrimSpace(def.BindTopologyStage) != "" || len(def.BindParallelGroup) > 0 {
				return nil
			}
			if m.PlannedWorkKnown != nil {
				known, kErr := m.PlannedWorkKnown(ctx, task.ParentSessionID, task.WorkflowWorkID)
				if kErr != nil || known {
					return kErr
				}
			}
			return toolguard.RejectFanoutTask("not_a_planned_fanout_phase", task)
		}
		return nil
	}
	if m.WorkerTasks == nil {
		return fmt.Errorf("workflow worker ledger unavailable")
	}
	tasks, err := m.WorkerTasks(ctx, run.ID)
	if err != nil {
		return err
	}
	isContinuation := false
	for _, prior := range tasks {
		if prior.SameStart(*task) {
			return nil
		}
		if task.ChildSessionID != "" && prior.ChildSessionID == task.ChildSessionID {
			if prior.WorkflowWorkID != task.WorkflowWorkID || prior.WorkflowPhase != task.WorkflowPhase {
				return toolguard.RejectFanoutTask("recovery_child_belongs_to_another_leg", task)
			}
			isContinuation = true
		}
	}
	for _, leg := range runstate.FanoutCoverage(plan, tasks, run.CurrentPhase) {
		if leg.ID != task.WorkflowWorkID {
			continue
		}
		if leg.AgentType != task.AgentType {
			return toolguard.RejectFanoutTask("planned_agent_mismatch", task)
		}
		if len(leg.Attempts) > 0 {
			if api.WorkerStatus(leg.Status).IsUnsettled() {
				return toolguard.RejectFanoutTask("planned_leg_already_active", task)
			}
		}
		if leg.Settled && !isContinuation {
			return toolguard.RejectFanoutTask("planned_leg_settled", task)
		}
		return nil
	}
	return toolguard.RejectFanoutTask("unknown_planned_leg", task)
}

func (m *Fanout) stampFanoutCoverage(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (map[string]any, error) {
	plan, ok := runstate.FanoutPlanForExecution(vars, run.CurrentPhase)
	if !ok {
		return vars, nil
	}
	if m.WorkerTasks == nil {
		return vars, fmt.Errorf("workflow worker ledger unavailable")
	}
	tasks, err := m.WorkerTasks(ctx, run.ID)
	if err != nil {
		return vars, err
	}
	coverage := runstate.FanoutCoverage(plan, tasks, run.CurrentPhase)
	settled := len(coverage) > 0
	for _, leg := range coverage {
		settled = settled && leg.Settled
	}
	vars = runstate.SetHostVar(vars, "fanout_coverage", coverage)
	vars = runstate.SetHostVar(vars, "fanout_settled", settled)
	return vars, nil
}

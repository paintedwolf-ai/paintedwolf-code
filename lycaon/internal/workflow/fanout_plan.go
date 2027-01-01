package workflow

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxLegSubjectRunes keeps a leg subject to one short checklist line.
const maxLegSubjectRunes = 60

// FanoutRequest is the plan that a coordinator states for the workers of its
// run's next phase. It replaces the plan that the phase had.
type FanoutRequest struct {
	// RunID and Phase are the phase the coordinator planned for. The plan is refused
	// once the run is anywhere else.
	RunID string
	Phase string
	// OperationID identifies the plan in the command journal.
	OperationID string
	AskRound    bool
	// Legs are in the order that gives them their work IDs.
	Legs        []runstate.FanoutPlanLeg
	Rationale   string
	ThreatModel string
}

// PlanSeed gives a session without a checklist its first items.
type PlanSeed interface {
	SeedIfMissingTx(ctx context.Context, tx *sql.Tx, sessionID, runID string, rows []progress.RowSpec) error
	Announce(ctx context.Context, sessionID string) error
}

// FanoutDecision is an accepted plan that is not committed yet. It holds the run's
// variables until Release. Nothing follows its commit but what Announce delivers.
type FanoutDecision struct {
	Run  *api.WorkflowRun
	Plan runstate.FanoutPlan

	service  *Fanout
	mutation runstate.CommandMutation
	release  func()
}

// DecidePlan judges q without committing it. The caller commits or drops the
// decision, and releases it either way. A refusal is a toolrejection.ToolReject.
func (f *Fanout) DecidePlan(ctx context.Context, q FanoutRequest) (*FanoutDecision, error) {
	unlock := f.Vars.LockOnce(q.RunID)
	decided, err := f.decidePlan(ctx, q)
	if err != nil {
		unlock()
		return nil, err
	}
	decided.release = unlock
	return decided, nil
}

func (f *Fanout) decidePlan(ctx context.Context, q FanoutRequest) (*FanoutDecision, error) {
	run, err := f.Runs.Get(ctx, q.RunID)
	if err != nil {
		return nil, err
	}
	manifest, err := f.Resolver.ForRun(ctx, run)
	if err != nil {
		return nil, err
	}
	def, err := manifest.CurrentPhase(run)
	if err != nil {
		return nil, err
	}
	if run.Status != api.WorkflowRunStatusRunning || run.CurrentPhase != q.Phase || !workflowdef.PhaseHasGate(def, "fanout_planned") {
		return nil, &toolrejection.ToolReject{Code: policycode.WorkflowFanoutUnavailable, Data: map[string]any{"phase": run.CurrentPhase}}
	}
	plan := runstate.FanoutPlan{
		Legs: make([]runstate.FanoutPlanLeg, len(q.Legs)), Rationale: strings.TrimSpace(q.Rationale), ThreatModel: strings.TrimSpace(q.ThreatModel),
		MaxAttempts: max(1, def.Fanout.MaxAttempts), Phase: def.Next,
	}
	for i, leg := range q.Legs {
		if plan.Legs[i], err = completeLeg(i, leg); err != nil {
			return nil, err
		}
	}
	if q.AskRound {
		if err := checkAskFanoutPlan(plan); err != nil {
			return nil, err
		}
	}
	limits := legLimits{
		allowed: f.Policy.RosterFor(run, manifest), reviewers: runstate.ReviewLoopFanoutExcludedAgents(manifest),
		max: FanoutPlanMaxLegsForPhase(manifest, def), threatModel: def.Fanout.RequireThreatModel, doneWhen: def.Fanout.RequireTaskCharter,
	}
	if err := limits.check(plan); err != nil {
		return nil, err
	}
	vars, err := f.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	vars = runstate.SetGateSatisfied(runstate.StampFanoutPlan(runstate.SeenHostAdvance(vars), plan), "fanout_planned", true)
	command := runstate.WithCommandOperation(runstate.WithExpectedRevision(ctx, run.Revision), q.OperationID)
	mutation, err := f.Journal.Mutation(command, run, "fanout_plan", plan, vars, nil, "", runstate.WorkerMutation{}, nil)
	if err != nil {
		return nil, err
	}
	return &FanoutDecision{Run: run, Plan: plan, service: f, mutation: mutation}, nil
}

// CommitTx stores the plan in the caller's transaction and gives a coordinator
// without a checklist one pending item for each leg, so that its progress gate
// opens on the plan. The caller calls Announce once that has committed.
func (d *FanoutDecision) CommitTx(ctx context.Context, tx *sql.Tx) error {
	if err := d.service.Journal.Commands.CommitCommandTx(ctx, tx, d.Run, d.mutation); err != nil {
		return err
	}
	if d.service.Progress == nil {
		return nil
	}
	items := make([]progress.RowSpec, len(d.Plan.Legs))
	for i, leg := range d.Plan.Legs {
		items[i] = progress.RowSpec{Label: leg.ID + " " + leg.Subject, State: progress.ProgressStatePending}
	}
	return d.service.Progress.SeedIfMissingTx(ctx, tx, d.Run.SessionID, d.Run.ID, items)
}

// Announce delivers the events that CommitTx wrote.
func (d *FanoutDecision) Announce(ctx context.Context) error {
	d.service.Journal.Commands.Announce()
	if d.service.Progress == nil {
		return nil
	}
	return d.service.Progress.Announce(ctx, d.Run.SessionID)
}

// Release unlocks the run's variables. It may be called more than once.
func (d *FanoutDecision) Release() {
	if d.release != nil {
		d.release()
		d.release = nil
	}
}

// legRefusal refuses a plan for its leg at index i, or for the whole of it when i
// is negative.
func legRefusal(i int, field, reason string, facts map[string]any) error {
	data := map[string]any{"field": field, "reason": reason}
	if i >= 0 {
		data["leg"] = i + 1
	}
	maps.Copy(data, facts)
	return &toolrejection.ToolReject{Code: policycode.WorkflowFanoutInvalid, Data: data}
}

// completeLeg gives a leg its work ID and its stored form, and checks what the leg
// says by itself.
func completeLeg(i int, leg runstate.FanoutPlanLeg) (runstate.FanoutPlanLeg, error) {
	leg.ID = fmt.Sprintf("leg-%d", i+1)
	leg.AgentType = strings.TrimSpace(leg.AgentType)
	leg.Subject = strings.Join(strings.Fields(leg.Subject), " ")
	leg.Prompt = strings.TrimSpace(leg.Prompt)
	for _, field := range []struct{ name, value string }{{"agent_type", leg.AgentType}, {"subject", leg.Subject}, {"prompt", leg.Prompt}} {
		if field.value == "" {
			return leg, legRefusal(i, field.name, "required", nil)
		}
	}
	var done []string
	for _, criterion := range leg.DoneWhen {
		if criterion = strings.TrimSpace(criterion); criterion != "" {
			done = append(done, criterion)
		}
	}
	leg.DoneWhen = done
	charter := api.WorkerTaskCharter{Goal: leg.Prompt, DoneWhen: leg.DoneWhen}
	if field, count, over := spawn.CharterListTooLong(charter); over {
		return leg, legRefusal(i, field, "too_many", map[string]any{"count": count, "limit": spawn.MaxTaskCharterItems})
	}
	if n := spawn.TaskCharterRunes(charter); len(leg.DoneWhen) > 0 && n > spawn.MaxTaskCharterRunes {
		return leg, legRefusal(i, "prompt", "too_long", map[string]any{"count": n, "limit": spawn.MaxTaskCharterRunes})
	}
	if n := utf8.RuneCountInString(leg.Subject); n > maxLegSubjectRunes {
		return leg, legRefusal(i, "subject", "too_long", map[string]any{"count": n, "limit": maxLegSubjectRunes})
	}
	if leg.Scope != nil {
		scope := *leg.Scope
		scope.Mode = cmp.Or(api.TaskScopeMode(strings.TrimSpace(string(scope.Mode))), api.TaskScopeModeRead)
		if scope.Mode != api.TaskScopeModeRead {
			return leg, legRefusal(i, "scope", "read_only", nil)
		}
		leg.Scope = &scope
	}
	return leg, nil
}

// legLimits are what a phase and its workflow allow of a plan.
type legLimits struct {
	allowed, reviewers []string
	max                int
	threatModel        bool
	doneWhen           bool
}

func (l legLimits) check(plan runstate.FanoutPlan) error {
	if len(plan.Legs) > l.max {
		return legRefusal(-1, "", "too_many_legs", map[string]any{"count": len(plan.Legs), "limit": l.max})
	}
	if l.threatModel && plan.ThreatModel == "" {
		return legRefusal(-1, "threat_model", "required", nil)
	}
	for i, leg := range plan.Legs {
		switch {
		case slices.Contains(l.reviewers, leg.AgentType):
			return legRefusal(i, "agent_type", "reviewer", map[string]any{"agent_type": leg.AgentType})
		case coordinatorAgent(leg.AgentType) || !slices.Contains(l.allowed, leg.AgentType):
			allowed := slices.DeleteFunc(slices.Clone(l.allowed), func(id string) bool { return coordinatorAgent(id) || slices.Contains(l.reviewers, id) })
			return legRefusal(i, "agent_type", "not_allowed", map[string]any{"agent_type": leg.AgentType, "workflow_allowed_agents": allowed})
		case l.doneWhen && len(leg.DoneWhen) == 0:
			return legRefusal(i, "done_when", "required", nil)
		}
	}
	return nil
}

// FanoutPlanMaxLegsForPhase returns the number of legs that a plan phase accepts.
func FanoutPlanMaxLegsForPhase(m workflowdef.Manifest, planPhase workflowdef.PhaseDef) int {
	const defaultMax = 5
	nextID := strings.TrimSpace(planPhase.Next)
	if nextID == "" {
		return defaultMax
	}
	exec, ok := m.PhaseByID(nextID)
	if !ok || exec.ParallelTask == nil || exec.ParallelTask.MaxWorkers <= 0 {
		return defaultMax
	}
	return exec.ParallelTask.MaxWorkers
}

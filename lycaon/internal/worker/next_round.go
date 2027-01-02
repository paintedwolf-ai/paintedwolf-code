package worker

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// NextRounds completes the job of a further round of a worker, on the worker's
// own child session.
type NextRounds struct {
	Lanes         *WorkerLanes
	Ops           *workerops.Service
	Queue         RoundQueue
	Tasks         WorkerTasks
	Workers       WorkersConfig
	Plan          *workerplan.Service
	Workflow      WorkflowTasks
	ComposePrompt ComposePrompt
}

// RoundQueue prepares a round's job and adds it in the caller's transaction.
type RoundQueue interface {
	PrepareEnqueue(ctx context.Context, projectID string, task *api.WorkerTask, earlier ...api.WorkerTask) error
	InsertTaskTx(ctx context.Context, tx *sql.Tx, task api.WorkerTask) error
	AnnounceTaskTx(ctx context.Context, tx *sql.Tx, jobID string) error
}

// latestRoundJob returns nil without error only before the first round.
func latestRoundJob(ctx context.Context, records *workerrecords.Store, actor workerrecords.Actor, w workerrecords.Worker, readTask func(context.Context, string) (*api.WorkerTask, bool, error)) (*api.WorkerTask, error) {
	rounds, err := records.RoundsBefore(ctx, actor, w.ID, 0, 1)
	if err != nil {
		return nil, err
	}
	if len(rounds) == 0 && w.NextRoundOrdinal == 1 {
		return nil, nil
	}
	if len(rounds) == 0 || rounds[0].Ordinal != w.NextRoundOrdinal-1 {
		return nil, fmt.Errorf("worker %s has no matching last round", w.ID)
	}
	task, found, err := readTask(ctx, rounds[0].JobID)
	if err != nil {
		return nil, err
	}
	if !found || task == nil {
		return nil, fmt.Errorf("worker %s has no job for its last round", w.ID)
	}
	if task.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		return nil, fmt.Errorf("%w: worker job %s scope is unreadable", db.ErrDamaged, task.ID)
	}
	return task, nil
}

// Prepare completes the job of the round that an instruction starts. Its prompt
// is the instruction, with the new goal when that changed; the conversation
// carries everything else. row tells the instructions of one command apart. It
// starts nothing.
func (n *NextRounds) Prepare(ctx context.Context, tctx tools.ToolContext, w workerrecords.Worker, plan workerops.InstructionPlan, row string) (api.WorkerTask, *reviewcoverage.Reservation, error) {
	none := api.WorkerTask{}
	agent, mode := w.AgentType, w.ScopeMode
	if plan.AgentType != "" {
		agent, mode = plan.AgentType, plan.ScopeMode
	}
	charter := w.Charter
	if plan.Goal != "" {
		charter = api.WorkerTaskCharter{Goal: plan.Goal}
	}
	// A worker started without a charter works toward its instruction.
	if charter.Goal == "" {
		charter.Goal = plan.Text
	}
	digest, err := rowDigest(plan, row)
	if err != nil {
		return none, nil, err
	}
	actor := coordinatorActor(tctx)
	scope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
	prior, err := latestRoundJob(ctx, n.Ops.Reader.Records, actor, w, n.Tasks.ReadTask)
	if err != nil {
		return none, nil, fmt.Errorf("read the worker's last round: %w", err)
	}
	taskScope, files := roundFocus(api.TaskScope{Mode: api.TaskScopeMode(mode)}, nil, w, prior)
	if lanes := n.Lanes; taskScope.Mode == api.TaskScopeModeWrite && len(tctx.Source.Roots) > 0 && lanes != nil && lanes.Lanes != nil && lanes.lineage != nil {
		lineage, err := lanes.lineage(ctx, scope.ProjectID, w.SessionID)
		if err != nil {
			return none, nil, err
		}
		if err := lanes.Lanes.CheckNextRoundWorkspace(ctx, lanes.State, lineage, lanes.Checkpoints, actor, w.ID, tctx.Source.Roots); err != nil {
			return none, nil, err
		}
	}
	outcome, err := n.Plan.CheckRoundAdmission(ctx, workerplan.RoundAdmissionRequest{
		Actor: actor, ProjectID: scope.ProjectID, Worker: w, ScopeMode: string(taskScope.Mode), WritePaths: taskScope.Paths,
	})
	if err != nil {
		return none, nil, err
	}
	if !outcome.Admitted() {
		return none, nil, outcome.ToolError()
	}
	task := api.WorkerTask{
		ID:              uuid.NewString(),
		ParentSessionID: w.SessionID,
		ChildSessionID:  w.ChildSessionID,
		AgentType:       agent,
		Prompt:          plan.Text,
		Brief:           charter.Goal,
		Scope:           &taskScope,
		Files:           files,
		WorkflowRunID:   w.WorkflowRunID,
		WorkflowPhase:   w.WorkflowPhase,
		WorkflowWorkID:  w.WorkflowWorkID,
		ProjectID:       scope.ProjectID,
		WorkspaceRootID: scope.WorkspaceRootID,
		WorkspacePath:   scope.WorkspacePath,
		SpawnReason:     api.SpawnReasonHumanRequest,
		Status:          api.WorkerStatusPending,
		ExecutionTarget: DefaultExecutionTarget(n.Workers),
		SourceCall:      api.WorkerSourceCall{ID: strings.TrimSpace(tctx.Identity.ToolCallID), ArgsDigest: digest},
	}
	if err := ApplyEnqueueDefaults(&task, scope, n.Workers); err != nil {
		return none, nil, err
	}
	var reservation *reviewcoverage.Reservation
	var review *reviewcoverage.Binding
	if n.Workflow != nil && (w.WorkflowRunID != "" || w.WorkflowWorkID != "") {
		if reservation, err = n.Workflow.BindWorkflowTask(ctx, tctx, w.WorkflowWorkID, &task); err != nil {
			return none, nil, err
		}
		if reservation != nil {
			review = &reservation.Binding
		}
	}
	task.Prompt = plan.Text
	if task.Prompt, err = n.ComposePrompt(ctx, tctx, agent, charter, &task, review); err != nil {
		return none, nil, err
	}
	return task, reservation, n.Queue.PrepareEnqueue(ctx, "", &task)
}

// job writes a prepared round's job, and what it reviews, in the transaction
// that records the round.
func (n *NextRounds) job(task api.WorkerTask, review *reviewcoverage.Reservation) *workerops.RoundJob {
	return &workerops.RoundJob{
		ID: task.ID, ExecutionTarget: string(task.ExecutionTarget),
		Insert: func(ctx context.Context, tx *sql.Tx) error {
			if review != nil {
				if err := n.Workflow.RecordReviewTx(ctx, tx, *review); err != nil {
					return err
				}
			}
			return n.Queue.InsertTaskTx(ctx, tx, task)
		},
		Announce: func(ctx context.Context, tx *sql.Tx) error { return n.Queue.AnnounceTaskTx(ctx, tx, task.ID) },
	}
}
